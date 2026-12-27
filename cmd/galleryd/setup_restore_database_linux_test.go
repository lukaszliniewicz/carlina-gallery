//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/lukaszliniewicz/carlina-gallery/internal/credentialkeys"
	"github.com/lukaszliniewicz/carlina-gallery/internal/database"
	"github.com/lukaszliniewicz/carlina-gallery/internal/identity"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

type restoreAdminFake struct {
	existing                        bool
	events                          *[]string
	owners                          map[string]string
	failRenameDestination           string
	failRenameWithoutMutationTarget string
	failedRename                    *bool
}

type restoreRoleAdminFake struct {
	states     []restoreRoleState
	observeErr error
	createErr  error
	events     *[]string
	observed   int
	created    int
}

func (fake *restoreRoleAdminFake) observeRole(context.Context) (restoreRoleState, error) {
	*fake.events = append(*fake.events, "role:observe")
	if fake.observeErr != nil {
		return restoreRoleState{}, fake.observeErr
	}
	if len(fake.states) == 0 {
		return restoreRoleState{}, errors.New("missing role observation")
	}
	index := fake.observed
	if index >= len(fake.states) {
		index = len(fake.states) - 1
	}
	fake.observed++
	return fake.states[index], nil
}

func (fake *restoreRoleAdminFake) createRole(context.Context) error {
	*fake.events = append(*fake.events, "role:create")
	fake.created++
	return fake.createErr
}

func exactCleanRestoreRoleState() restoreRoleState {
	return restoreRoleState{postgresVersionNum: database.SetupTopologyPostgreSQLMajor * 10000, dataDirectory: setupRestorePGDataDirectory, exists: true, login: true}
}

func missingCleanRestoreRoleState() restoreRoleState {
	return restoreRoleState{postgresVersionNum: database.SetupTopologyPostgreSQLMajor * 10000, dataDirectory: setupRestorePGDataDirectory}
}

func (fake restoreAdminFake) exists(context.Context, string) (bool, error) {
	*fake.events = append(*fake.events, "exists")
	return fake.existing, nil
}

func (fake restoreAdminFake) create(context.Context, string) error {
	*fake.events = append(*fake.events, "create")
	return nil
}

func (fake restoreAdminFake) owner(_ context.Context, name string) (string, bool, error) {
	*fake.events = append(*fake.events, "owner:"+name)
	owner, exists := fake.owners[name]
	return owner, exists, nil
}

func (fake restoreAdminFake) terminate(_ context.Context, names ...string) error {
	*fake.events = append(*fake.events, "terminate:"+strings.Join(names, ","))
	return nil
}

func (fake restoreAdminFake) rename(_ context.Context, source, destination string) error {
	*fake.events = append(*fake.events, "rename:"+source+":"+destination)
	if destination == fake.failRenameWithoutMutationTarget && fake.failedRename != nil && !*fake.failedRename {
		*fake.failedRename = true
		return errors.New("rename failed before mutation")
	}
	if fake.owners != nil {
		fake.owners[destination] = fake.owners[source]
		delete(fake.owners, source)
	}
	if destination == fake.failRenameDestination && fake.failedRename != nil && !*fake.failedRename {
		*fake.failedRename = true
		return errors.New("ambiguous rename")
	}
	return nil
}

func TestSetupRestoreDatabaseRunnerEnsuresOnlyExactCleanRestoreRole(t *testing.T) {
	document := testSetupDatabaseInitializeDocument(t)
	for _, test := range []struct {
		name       string
		states     []restoreRoleState
		want       error
		wantEvents []string
		created    int
	}{
		{name: "exact is idempotent", states: []restoreRoleState{exactCleanRestoreRoleState()}, wantEvents: []string{"role:observe"}},
		{name: "missing is created then reobserved", states: []restoreRoleState{missingCleanRestoreRoleState(), exactCleanRestoreRoleState()},
			wantEvents: []string{"role:observe", "role:create", "role:observe"}, created: 1},
		{name: "non login role conflicts", states: []restoreRoleState{func() restoreRoleState { state := exactCleanRestoreRoleState(); state.login = false; return state }()}, want: setupapply.ErrRestoreConflict, wantEvents: []string{"role:observe"}},
		{name: "superuser role conflicts", states: []restoreRoleState{func() restoreRoleState { state := exactCleanRestoreRoleState(); state.superuser = true; return state }()}, want: setupapply.ErrRestoreConflict, wantEvents: []string{"role:observe"}},
		{name: "createdb role conflicts", states: []restoreRoleState{func() restoreRoleState { state := exactCleanRestoreRoleState(); state.createDB = true; return state }()}, want: setupapply.ErrRestoreConflict, wantEvents: []string{"role:observe"}},
		{name: "createrole role conflicts", states: []restoreRoleState{func() restoreRoleState { state := exactCleanRestoreRoleState(); state.createRole = true; return state }()}, want: setupapply.ErrRestoreConflict, wantEvents: []string{"role:observe"}},
		{name: "replication role conflicts", states: []restoreRoleState{func() restoreRoleState { state := exactCleanRestoreRoleState(); state.replication = true; return state }()}, want: setupapply.ErrRestoreConflict, wantEvents: []string{"role:observe"}},
		{name: "bypass rls role conflicts", states: []restoreRoleState{func() restoreRoleState { state := exactCleanRestoreRoleState(); state.bypassRLS = true; return state }()}, want: setupapply.ErrRestoreConflict, wantEvents: []string{"role:observe"}},
		{name: "membership conflicts", states: []restoreRoleState{func() restoreRoleState { state := exactCleanRestoreRoleState(); state.membership = true; return state }()}, want: setupapply.ErrRestoreConflict, wantEvents: []string{"role:observe"}},
		{name: "postgres major conflicts", states: []restoreRoleState{func() restoreRoleState {
			state := missingCleanRestoreRoleState()
			state.postgresVersionNum = 170000
			return state
		}()}, want: setupapply.ErrRestoreConflict, wantEvents: []string{"role:observe"}},
		{name: "cluster data directory conflicts", states: []restoreRoleState{func() restoreRoleState {
			state := missingCleanRestoreRoleState()
			state.dataDirectory = "/other"
			return state
		}()}, want: setupapply.ErrRestoreConflict, wantEvents: []string{"role:observe"}},
		{name: "canonical database conflicts", states: []restoreRoleState{func() restoreRoleState {
			state := missingCleanRestoreRoleState()
			state.canonicalDatabaseExists = true
			return state
		}()}, want: setupapply.ErrRestoreConflict, wantEvents: []string{"role:observe"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			events := []string{}
			roles := &restoreRoleAdminFake{states: test.states, events: &events}
			runner := linuxSetupRestoreDatabaseRunner{admin: restoreAdminFake{events: &events}, roles: roles}
			err := runner.EnsureCleanRestoreRole(context.Background(), document)
			if !errors.Is(err, test.want) {
				t.Fatalf("EnsureCleanRestoreRole() error = %v, want %v", err, test.want)
			}
			if roles.created != test.created || !reflect.DeepEqual(events, test.wantEvents) {
				t.Fatalf("created/events = %d/%#v, want %d/%#v", roles.created, events, test.created, test.wantEvents)
			}
		})
	}
}

func TestSetupRestoreDatabaseRunnerCleanRoleErrorsAreRedactedAndDoNotTouchDatabaseAdmin(t *testing.T) {
	document := testSetupDatabaseInitializeDocument(t)
	events := []string{}
	roles := &restoreRoleAdminFake{observeErr: errors.New("postgres password=not-for-output"), events: &events}
	runner := linuxSetupRestoreDatabaseRunner{admin: restoreAdminFake{events: &events}, roles: roles}
	err := runner.EnsureCleanRestoreRole(context.Background(), document)
	if !errors.Is(err, setupapply.ErrRestorePending) || strings.Contains(err.Error(), "password") {
		t.Fatalf("redacted role error = %v", err)
	}
	if !reflect.DeepEqual(events, []string{"role:observe"}) {
		t.Fatalf("role failure invoked database operations: %#v", events)
	}

	events = nil
	if err := runner.EnsureCleanRestoreRole(context.Background(), setup.InstallationDocument{}); !errors.Is(err, setupapply.ErrRestoreConflict) || len(events) != 0 {
		t.Fatalf("invalid document error/events = %v/%#v", err, events)
	}
}

func TestSetupRestoreDatabaseRunnerCleanRoleCreateFailureIsRedacted(t *testing.T) {
	document := testSetupDatabaseInitializeDocument(t)
	events := []string{}
	roles := &restoreRoleAdminFake{states: []restoreRoleState{missingCleanRestoreRoleState()}, createErr: errors.New("role create SQL details"), events: &events}
	runner := linuxSetupRestoreDatabaseRunner{roles: roles}
	err := runner.EnsureCleanRestoreRole(context.Background(), document)
	if !errors.Is(err, setupapply.ErrRestorePending) || strings.Contains(err.Error(), "SQL") {
		t.Fatalf("redacted create error = %v", err)
	}
	if !reflect.DeepEqual(events, []string{"role:observe", "role:create"}) {
		t.Fatalf("create failure events = %#v", events)
	}
}

func TestSetupRestoreDatabaseRunnerCreatesOrReusesExactStaging(t *testing.T) {
	for _, test := range []struct {
		name     string
		existing bool
		want     setupapply.RestoreDatabaseStatus
		mode     string
	}{
		{name: "create", want: setupapply.RestoreDatabasePrepared, mode: "restore"},
		{name: "reuse", existing: true, want: setupapply.RestoreDatabaseUnchanged, mode: "inspect"},
	} {
		t.Run(test.name, func(t *testing.T) {
			document := testSetupDatabaseInitializeDocument(t)
			manifest := testSetupRestoreManifest(document)
			events := []string{}
			runner := linuxSetupRestoreDatabaseRunner{admin: restoreAdminFake{existing: test.existing, events: &events},
				child: func(_ context.Context, _ setup.InstallationDocument, _, _ *os.File, databaseName string, restore bool) (setupRestoreDatabaseDTO, error) {
					events = append(events, "child")
					wantName, _ := setupapply.RestoreStagingDatabaseName(manifest.BackupID)
					if databaseName != wantName || restore != (test.mode == "restore") {
						t.Fatalf("child database/mode = %q/%v", databaseName, restore)
					}
					return setupRestoreDatabaseDTO{Version: setupRestoreDatabaseVersion, InstallationID: manifest.InstallationID,
						SchemaVersion: manifest.SchemaVersion, MigrationDigest: manifest.MigrationDigest,
						CredentialGeneration: manifest.CredentialGeneration, ActiveKeyID: manifest.ActiveKeyID,
						Extensions: append([]setupapply.BackupExtension(nil), manifest.Extensions...), VerifiedEnvelopeCount: 4}, nil
				}}
			executable, archive := restoreTestFiles(t)
			result, err := runner.RestoreDatabase(context.Background(), document, executable, archive, manifest)
			if err != nil || result.Status != test.want || result.Facts.VerifiedEnvelopeCount != 4 {
				t.Fatalf("restore result=%#v err=%v", result, err)
			}
			retained, _ := setupapply.RestoreRetainedDatabaseName(manifest.BackupID)
			wantEvents := []string{"owner:" + retained, "exists", "child"}
			if !test.existing {
				wantEvents = []string{"owner:" + retained, "exists", "create", "child"}
			}
			if !reflect.DeepEqual(events, wantEvents) {
				t.Fatalf("events=%#v want=%#v", events, wantEvents)
			}
		})
	}
}

func TestSetupRestoreDatabaseRunnerPromotesWithoutDroppingEitherDatabase(t *testing.T) {
	document := testSetupDatabaseInitializeDocument(t)
	manifest := testSetupRestoreManifest(document)
	staging, _ := setupapply.RestoreStagingDatabaseName(manifest.BackupID)
	retained, _ := setupapply.RestoreRetainedDatabaseName(manifest.BackupID)
	events := []string{}
	owners := map[string]string{document.PostgreSQLDatabase: database.SetupTopologyApplicationRole, staging: database.SetupTopologyApplicationRole}
	runner := linuxSetupRestoreDatabaseRunner{admin: restoreAdminFake{events: &events, owners: owners},
		child: func(_ context.Context, _ setup.InstallationDocument, _, _ *os.File, databaseName string, restore bool) (setupRestoreDatabaseDTO, error) {
			events = append(events, "child:"+databaseName)
			if databaseName != document.PostgreSQLDatabase || restore {
				t.Fatalf("child database/mode = %q/%v", databaseName, restore)
			}
			return setupRestoreDatabaseDTO{Version: setupRestoreDatabaseVersion, InstallationID: manifest.InstallationID,
				SchemaVersion: manifest.SchemaVersion, MigrationDigest: manifest.MigrationDigest,
				CredentialGeneration: manifest.CredentialGeneration, ActiveKeyID: manifest.ActiveKeyID,
				Extensions: append([]setupapply.BackupExtension(nil), manifest.Extensions...), VerifiedEnvelopeCount: 4}, nil
		}}
	executable, archive := restoreTestFiles(t)
	result, err := runner.PromoteDatabase(context.Background(), document, executable, archive, manifest)
	if err != nil || result.Status != setupapply.RestoreDatabasePromoted || result.Facts.VerifiedEnvelopeCount != 4 {
		t.Fatalf("promotion result=%#v err=%v", result, err)
	}
	if owners[document.PostgreSQLDatabase] != database.SetupTopologyApplicationRole || owners[retained] != database.SetupTopologyApplicationRole || owners[staging] != "" {
		t.Fatalf("owners after promotion=%#v", owners)
	}
	wantTail := []string{"terminate:" + document.PostgreSQLDatabase + "," + staging,
		"rename:" + document.PostgreSQLDatabase + ":" + retained, "terminate:" + staging,
		"rename:" + staging + ":" + document.PostgreSQLDatabase, "child:" + document.PostgreSQLDatabase}
	joined := strings.Join(events, "|")
	for _, want := range wantTail {
		if !strings.Contains(joined, want) {
			t.Fatalf("events=%#v missing %q", events, want)
		}
	}

	events = nil
	result, err = runner.PromoteDatabase(context.Background(), document, executable, archive, manifest)
	if err != nil || result.Status != setupapply.RestoreDatabaseActivated {
		t.Fatalf("idempotent promotion=%#v err=%v events=%#v", result, err, events)
	}
}

func TestSetupRestoreDatabaseRunnerResumesAfterAmbiguousFirstRename(t *testing.T) {
	document := testSetupDatabaseInitializeDocument(t)
	manifest := testSetupRestoreManifest(document)
	staging, _ := setupapply.RestoreStagingDatabaseName(manifest.BackupID)
	retained, _ := setupapply.RestoreRetainedDatabaseName(manifest.BackupID)
	events := []string{}
	owners := map[string]string{document.PostgreSQLDatabase: database.SetupTopologyApplicationRole, staging: database.SetupTopologyApplicationRole}
	failed := false
	admin := restoreAdminFake{events: &events, owners: owners, failRenameDestination: retained, failedRename: &failed}
	runner := linuxSetupRestoreDatabaseRunner{admin: admin,
		child: func(_ context.Context, _ setup.InstallationDocument, _, _ *os.File, _ string, _ bool) (setupRestoreDatabaseDTO, error) {
			return setupRestoreDatabaseDTO{Version: setupRestoreDatabaseVersion, InstallationID: manifest.InstallationID,
				SchemaVersion: manifest.SchemaVersion, MigrationDigest: manifest.MigrationDigest,
				CredentialGeneration: manifest.CredentialGeneration, ActiveKeyID: manifest.ActiveKeyID,
				Extensions: append([]setupapply.BackupExtension(nil), manifest.Extensions...), VerifiedEnvelopeCount: 1}, nil
		}}
	executable, archive := restoreTestFiles(t)
	if _, err := runner.PromoteDatabase(context.Background(), document, executable, archive, manifest); !errors.Is(err, setupapply.ErrRestorePending) ||
		owners[retained] == "" || owners[staging] == "" || owners[document.PostgreSQLDatabase] != "" {
		t.Fatalf("ambiguous first promotion error=%v owners=%#v", err, owners)
	}
	result, err := runner.PromoteDatabase(context.Background(), document, executable, archive, manifest)
	if err != nil || result.Status != setupapply.RestoreDatabasePromoted || owners[document.PostgreSQLDatabase] == "" || owners[retained] == "" || owners[staging] != "" {
		t.Fatalf("resumed promotion=%#v err=%v owners=%#v", result, err, owners)
	}
}

func TestSetupRestoreDatabaseRunnerPromotesCleanHostStagingWithoutRetainedDatabase(t *testing.T) {
	document := testSetupDatabaseInitializeDocument(t)
	manifest := testSetupRestoreManifest(document)
	manifest.RestoreProtocol = 2
	staging, _ := setupapply.RestoreStagingDatabaseName(manifest.BackupID)
	retained, _ := setupapply.RestoreRetainedDatabaseName(manifest.BackupID)
	events := []string{}
	owners := map[string]string{staging: database.SetupTopologyApplicationRole}
	runner := linuxSetupRestoreDatabaseRunner{admin: restoreAdminFake{events: &events, owners: owners},
		child: func(_ context.Context, _ setup.InstallationDocument, _, _ *os.File, databaseName string, restore bool) (setupRestoreDatabaseDTO, error) {
			events = append(events, "child:"+databaseName)
			if databaseName != document.PostgreSQLDatabase || restore {
				t.Fatalf("child database/mode = %q/%v", databaseName, restore)
			}
			return setupRestoreDatabaseDTO{Version: setupRestoreDatabaseVersion, InstallationID: manifest.InstallationID,
				SchemaVersion: manifest.SchemaVersion, MigrationDigest: manifest.MigrationDigest,
				CredentialGeneration: manifest.CredentialGeneration, ActiveKeyID: manifest.ActiveKeyID,
				Extensions: append([]setupapply.BackupExtension(nil), manifest.Extensions...), VerifiedEnvelopeCount: 4}, nil
		}}
	executable, archive := restoreTestFiles(t)
	result, err := runner.PromoteCleanDatabase(context.Background(), document, executable, archive, manifest)
	if err != nil || result.Status != setupapply.RestoreDatabasePromoted || result.Facts.VerifiedEnvelopeCount != 4 {
		t.Fatalf("clean-host promotion result=%#v err=%v", result, err)
	}
	if owners[document.PostgreSQLDatabase] != database.SetupTopologyApplicationRole || owners[staging] != "" || owners[retained] != "" {
		t.Fatalf("owners after clean-host promotion=%#v", owners)
	}
	wantEvents := []string{
		"owner:" + document.PostgreSQLDatabase, "owner:" + staging, "owner:" + retained,
		"terminate:" + staging, "rename:" + staging + ":" + document.PostgreSQLDatabase,
		"owner:" + document.PostgreSQLDatabase, "owner:" + staging, "owner:" + retained,
		"child:" + document.PostgreSQLDatabase,
	}
	if !reflect.DeepEqual(events, wantEvents) {
		t.Fatalf("events=%#v want=%#v", events, wantEvents)
	}

	events = nil
	result, err = runner.PromoteCleanDatabase(context.Background(), document, executable, archive, manifest)
	if err != nil || result.Status != setupapply.RestoreDatabaseActivated || owners[retained] != "" {
		t.Fatalf("idempotent clean-host promotion=%#v err=%v owners=%#v", result, err, owners)
	}
	wantRerun := []string{
		"owner:" + document.PostgreSQLDatabase, "owner:" + staging, "owner:" + retained,
		"child:" + document.PostgreSQLDatabase,
	}
	if !reflect.DeepEqual(events, wantRerun) {
		t.Fatalf("rerun events=%#v want=%#v", events, wantRerun)
	}
}

func TestSetupRestoreDatabaseRunnerResumesCleanHostPromotionAfterRenameFailure(t *testing.T) {
	document := testSetupDatabaseInitializeDocument(t)
	manifest := testSetupRestoreManifest(document)
	manifest.RestoreProtocol = 2
	staging, _ := setupapply.RestoreStagingDatabaseName(manifest.BackupID)
	retained, _ := setupapply.RestoreRetainedDatabaseName(manifest.BackupID)
	events := []string{}
	owners := map[string]string{staging: database.SetupTopologyApplicationRole}
	failed := false
	runner := linuxSetupRestoreDatabaseRunner{admin: restoreAdminFake{events: &events, owners: owners,
		failRenameWithoutMutationTarget: document.PostgreSQLDatabase, failedRename: &failed},
		child: func(_ context.Context, _ setup.InstallationDocument, _, _ *os.File, _ string, _ bool) (setupRestoreDatabaseDTO, error) {
			return setupRestoreDatabaseDTO{Version: setupRestoreDatabaseVersion, InstallationID: manifest.InstallationID,
				SchemaVersion: manifest.SchemaVersion, MigrationDigest: manifest.MigrationDigest,
				CredentialGeneration: manifest.CredentialGeneration, ActiveKeyID: manifest.ActiveKeyID,
				Extensions: append([]setupapply.BackupExtension(nil), manifest.Extensions...), VerifiedEnvelopeCount: 1}, nil
		}}
	executable, archive := restoreTestFiles(t)
	if _, err := runner.PromoteCleanDatabase(context.Background(), document, executable, archive, manifest); !errors.Is(err, setupapply.ErrRestorePending) ||
		!failed || owners[staging] != database.SetupTopologyApplicationRole || owners[document.PostgreSQLDatabase] != "" || owners[retained] != "" {
		t.Fatalf("failed clean-host promotion error=%v failed=%v owners=%#v", err, failed, owners)
	}

	result, err := runner.PromoteCleanDatabase(context.Background(), document, executable, archive, manifest)
	if err != nil || result.Status != setupapply.RestoreDatabasePromoted || owners[document.PostgreSQLDatabase] == "" || owners[staging] != "" || owners[retained] != "" {
		t.Fatalf("resumed clean-host promotion=%#v err=%v owners=%#v", result, err, owners)
	}
}

func TestSetupRestoreDatabaseRunnerRejectsCleanHostConflicts(t *testing.T) {
	document := testSetupDatabaseInitializeDocument(t)
	manifest := testSetupRestoreManifest(document)
	manifest.RestoreProtocol = 2
	staging, _ := setupapply.RestoreStagingDatabaseName(manifest.BackupID)
	retained, _ := setupapply.RestoreRetainedDatabaseName(manifest.BackupID)
	for _, test := range []struct {
		name     string
		protocol uint32
		owners   map[string]string
	}{
		{name: "wrong staging owner", protocol: 2, owners: map[string]string{staging: "unexpected_role"}},
		{name: "all database states present", protocol: 2, owners: map[string]string{
			document.PostgreSQLDatabase: database.SetupTopologyApplicationRole,
			staging:                     database.SetupTopologyApplicationRole,
			retained:                    database.SetupTopologyApplicationRole,
		}},
		{name: "canonical and staging without retained", protocol: 2, owners: map[string]string{
			document.PostgreSQLDatabase: database.SetupTopologyApplicationRole,
			staging:                     database.SetupTopologyApplicationRole,
		}},
		{name: "retained without canonical", protocol: 2, owners: map[string]string{retained: database.SetupTopologyApplicationRole}},
		{name: "legacy protocol clean topology", protocol: 1, owners: map[string]string{staging: database.SetupTopologyApplicationRole}},
	} {
		t.Run(test.name, func(t *testing.T) {
			events := []string{}
			candidate := manifest
			candidate.RestoreProtocol = test.protocol
			runner := linuxSetupRestoreDatabaseRunner{admin: restoreAdminFake{events: &events, owners: test.owners},
				child: func(context.Context, setup.InstallationDocument, *os.File, *os.File, string, bool) (setupRestoreDatabaseDTO, error) {
					events = append(events, "child")
					return setupRestoreDatabaseDTO{}, nil
				}}
			executable, archive := restoreTestFiles(t)
			if _, err := runner.PromoteCleanDatabase(context.Background(), document, executable, archive, candidate); !errors.Is(err, setupapply.ErrRestoreConflict) {
				t.Fatalf("conflict error=%v", err)
			}
			for _, event := range events {
				if strings.HasPrefix(event, "terminate:") || strings.HasPrefix(event, "rename:") || event == "child" {
					t.Fatalf("conflicting topology mutated or verified: events=%#v", events)
				}
			}
		})
	}
}

func TestSetupRestoreDatabaseRunnerOrdinaryPromotionRejectsNoRetainedTopologies(t *testing.T) {
	document := testSetupDatabaseInitializeDocument(t)
	manifest := testSetupRestoreManifest(document)
	manifest.RestoreProtocol = setupRestoreCleanHostProtocol
	staging, _ := setupapply.RestoreStagingDatabaseName(manifest.BackupID)
	retained, _ := setupapply.RestoreRetainedDatabaseName(manifest.BackupID)
	for _, test := range []struct {
		name   string
		owners map[string]string
	}{
		{name: "staging only", owners: map[string]string{staging: database.SetupTopologyApplicationRole}},
		{name: "canonical only", owners: map[string]string{document.PostgreSQLDatabase: database.SetupTopologyApplicationRole}},
	} {
		t.Run(test.name, func(t *testing.T) {
			events := []string{}
			runner := linuxSetupRestoreDatabaseRunner{admin: restoreAdminFake{events: &events, owners: test.owners},
				child: func(context.Context, setup.InstallationDocument, *os.File, *os.File, string, bool) (setupRestoreDatabaseDTO, error) {
					t.Fatal("ordinary promotion must not verify a no-retained topology")
					return setupRestoreDatabaseDTO{}, nil
				}}
			executable, archive := restoreTestFiles(t)
			if _, err := runner.PromoteDatabase(context.Background(), document, executable, archive, manifest); !errors.Is(err, setupapply.ErrRestoreConflict) {
				t.Fatalf("ordinary protocol-2 promotion error=%v", err)
			}
			wantEvents := []string{
				"owner:" + document.PostgreSQLDatabase, "owner:" + staging, "owner:" + retained,
			}
			if !reflect.DeepEqual(events, wantEvents) {
				t.Fatalf("ordinary protocol-2 events=%#v want=%#v", events, wantEvents)
			}
		})
	}
}

func TestSetupRestoreDatabaseChildOrdersRestoreAndVerification(t *testing.T) {
	document := testSetupDatabaseInitializeDocument(t)
	archive, err := os.CreateTemp(t.TempDir(), "archive-")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Write([]byte("PGDMP")); err != nil {
		t.Fatal(err)
	}
	if _, err := archive.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	events := []string{}
	snapshot := setupBackupDatabaseSnapshot{InstallationID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", SchemaVersion: 16,
		MigrationDigest: strings.Repeat("a", 64), CredentialGeneration: 1, ActiveKeyID: document.ActiveKeyID,
		Extensions: []setupapply.BackupExtension{{Name: "postgis", Version: "3.4"}, {Name: "vector", Version: "0.8"}}}
	cipher, err := identity.NewCredentialCipher(document.ActiveKeyID, bytes.Repeat([]byte{0x41}, 32))
	if err != nil {
		t.Fatal(err)
	}
	keyring, err := identity.NewCredentialKeyring(cipher)
	if err != nil {
		t.Fatal(err)
	}
	dependencies := setupRestoreDatabaseDependencies{
		restoreArchive: func(context.Context, *os.File, string) error { events = append(events, "restore"); return nil },
		openPool: func(context.Context, string) (*pgxpool.Pool, error) {
			events = append(events, "open")
			return &pgxpool.Pool{}, nil
		},
		closePool:      func(*pgxpool.Pool) { events = append(events, "close") },
		requireCurrent: func(context.Context, *pgxpool.Pool) error { events = append(events, "current"); return nil },
		readSnapshot: func(context.Context, setupBackupDatabaseQuerier) (setupBackupDatabaseSnapshot, error) {
			events = append(events, "snapshot")
			return snapshot, nil
		},
		verifyIdentity: func(context.Context, *pgxpool.Pool, string) error { events = append(events, "identity"); return nil },
		verifyRecovery: func(context.Context, *pgxpool.Pool, *identity.CredentialKeyring) (credentialkeys.RecoveryVerification, error) {
			events = append(events, "envelopes")
			return credentialkeys.RecoveryVerification{Generation: 1, VerifiedEnvelopeCount: 4}, nil
		},
		loadKeyring: func(string, string, string) (*identity.CredentialKeyring, error) {
			events = append(events, "keyring")
			return keyring, nil
		},
	}
	var stdout bytes.Buffer
	err = runSetupRestoreDatabaseWithDependencies(nil, &stdout, func() bool { return true },
		func() (setup.InstallationDocument, bool) { return document, true }, func() bool { return true },
		func() (*os.File, bool) { return archive, true }, func() (string, bool, bool) { return "carlina_restore_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", true, true }, dependencies)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"restore", "open", "identity", "current", "snapshot", "keyring", "envelopes", "close"}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("events=%#v want=%#v", events, want)
	}
	if dto, ok := decodeSetupRestoreDatabaseDTO(stdout.Bytes()); !ok || dto.VerifiedEnvelopeCount != 4 {
		t.Fatalf("DTO=%#v ok=%v", dto, ok)
	}
}

func TestSetupRestoreCommandsAreFixed(t *testing.T) {
	databaseName := "carlina_restore_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	wantRestore := []string{"--single-transaction", "--exit-on-error", "--no-owner", "--no-acl", "--dbname=" + setupRestoreDatabaseDSN(databaseName)}
	if got := setupRestorePGRestoreArguments(databaseName); !reflect.DeepEqual(got, wantRestore) {
		t.Fatalf("pg_restore args=%#v", got)
	}
	for _, operation := range []restoreAdminOperation{restoreAdminInspect, restoreAdminCreate, restoreAdminExtensions} {
		command, args, ok := postgresRestoreCommand(operation, databaseName)
		if !ok || (command != setupRestorePsqlCommand && command != setupRestoreCreatedbCommand) || len(args) == 0 || strings.Join(args, " ") == "" {
			t.Fatalf("admin operation %d = %q %#v %v", operation, command, args, ok)
		}
	}
}

func TestSetupCleanRestoreRoleCommandsAndProcessBoundaryAreFixed(t *testing.T) {
	for _, test := range []struct {
		operation restoreAdminOperation
		prefix    []string
	}{
		{operation: restoreAdminInspectRole, prefix: []string{
			"--no-psqlrc", "--quiet", "--tuples-only", "--no-align", "--host=/var/run/postgresql", "--port=5432", "--username=postgres", "--dbname=postgres",
		}},
		{operation: restoreAdminCreateRole, prefix: []string{
			"--no-psqlrc", "--quiet", "--set=ON_ERROR_STOP=1", "--host=/var/run/postgresql", "--port=5432", "--username=postgres", "--dbname=postgres",
		}},
	} {
		operation := test.operation
		command, arguments, ok := postgresRestoreCommand(operation, database.SetupTopologyApplicationDatabase)
		if !ok || command != setupRestorePsqlCommand || len(arguments) != len(test.prefix)+1 || !reflect.DeepEqual(arguments[:len(test.prefix)], test.prefix) ||
			!strings.HasPrefix(arguments[len(arguments)-1], "--command=") {
			t.Fatalf("operation %d command/arguments = %q/%#v", operation, command, arguments)
		}
		joined := strings.Join(arguments, " ")
		if !strings.Contains(joined, "--dbname=postgres") || strings.Contains(joined, "CREATE DATABASE") || strings.Contains(joined, "CREATE EXTENSION") ||
			strings.Contains(joined, "carlina_restore_") {
			t.Fatalf("operation %d widened clean role command: %q", operation, joined)
		}
		if operation == restoreAdminInspectRole && (!strings.Contains(joined, "server_version_num") || !strings.Contains(joined, "data_directory") ||
			!strings.Contains(joined, "pg_auth_members")) {
			t.Fatalf("role inspection does not bind exact topology: %q", joined)
		}
		if operation == restoreAdminCreateRole && !strings.Contains(joined, "CREATE ROLE \"nc-gallery\" LOGIN NOSUPERUSER NOCREATEDB NOCREATEROLE NOREPLICATION NOBYPASSRLS") {
			t.Fatalf("role create command = %q", joined)
		}
	}
	if _, _, ok := postgresRestoreCommand(restoreAdminInspectRole, "not-canonical"); ok {
		t.Fatal("role inspection accepted a caller-selected database")
	}

	command, _, _, err := newPostgresRestoreCommand(context.Background(), 71, 72, restoreAdminInspectRole, database.SetupTopologyApplicationDatabase)
	if err != nil || command.Path != setupRestorePsqlCommand || command.Dir != "/" ||
		!reflect.DeepEqual(command.Env, []string{"LC_ALL=C", "LANG=C", "PGAPPNAME=carlina-setup-restore-admin"}) ||
		command.SysProcAttr == nil || command.SysProcAttr.Credential == nil || command.SysProcAttr.Credential.Uid != 71 ||
		command.SysProcAttr.Credential.Gid != 72 || len(command.SysProcAttr.Credential.Groups) != 0 {
		t.Fatalf("fixed role command boundary = %#v, err=%v", command, err)
	}
}

func TestPostgresRestoreRoleAdminUsesOnlyFixedRoleOperations(t *testing.T) {
	calls := []restoreAdminOperation{}
	admin := postgresRestoreRoleAdmin{run: func(_ context.Context, operation restoreAdminOperation, databaseName string, additional ...string) ([]byte, error) {
		if databaseName != database.SetupTopologyApplicationDatabase || len(additional) != 0 {
			t.Fatalf("role admin widened invocation: operation=%d database=%q additional=%#v", operation, databaseName, additional)
		}
		calls = append(calls, operation)
		switch operation {
		case restoreAdminInspectRole:
			return []byte("160000|" + setupRestorePGDataDirectory + "|0|1|1|0|0|0|0|0|0\n"), nil
		case restoreAdminCreateRole:
			return nil, nil
		default:
			t.Fatalf("role admin invoked non-role operation %d", operation)
			return nil, nil
		}
	}}
	state, err := admin.observeRole(context.Background())
	if err != nil || !state.isExactCleanRestoreRole() {
		t.Fatalf("role observation = %#v/%v", state, err)
	}
	if err := admin.createRole(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(calls, []restoreAdminOperation{restoreAdminInspectRole, restoreAdminCreateRole}) {
		t.Fatalf("role operations = %#v", calls)
	}
}

func TestParseSetupRestoreRoleStateRequiresExactClosedOutput(t *testing.T) {
	exactMinor := exactCleanRestoreRoleState()
	exactMinor.postgresVersionNum = 160012
	for _, test := range []struct {
		name   string
		output string
		want   restoreRoleState
		ok     bool
	}{
		{name: "exact", output: "160012|" + setupRestorePGDataDirectory + "|0|1|1|0|0|0|0|0|0\n", want: exactMinor, ok: true},
		{name: "missing", output: "160000|" + setupRestorePGDataDirectory + "|0|0|||||||\n", want: missingCleanRestoreRoleState(), ok: true},
		{name: "missing role attributes are malformed", output: "160000|" + setupRestorePGDataDirectory + "|0|0|0||||||\n"},
		{name: "extra line", output: "160000|" + setupRestorePGDataDirectory + "|0|0|||||||\nextra\n"},
		{name: "bad value", output: "160000|" + setupRestorePGDataDirectory + "|0|1|t|0|0|0|0|0|0\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			state, err := parseSetupRestoreRoleState([]byte(test.output))
			if (err == nil) != test.ok {
				t.Fatalf("parse error = %v, want success=%v", err, test.ok)
			}
			if test.ok && !reflect.DeepEqual(state, test.want) {
				t.Fatalf("state = %#v, want %#v", state, test.want)
			}
		})
	}
}

func TestSetupCleanRestoreDatabaseRunnerFactory(t *testing.T) {
	if newSetupCleanRestoreDatabaseRunner() == nil {
		t.Fatal("clean restore factory returned nil")
	}
}

func testSetupRestoreManifest(document setup.InstallationDocument) setupapply.BackupManifest {
	return setupapply.BackupManifest{BackupID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", SetupDigest: document.Digest,
		InstallationID: "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", SchemaVersion: 16,
		MigrationDigest: strings.Repeat("a", 64), CredentialGeneration: 1, ActiveKeyID: document.ActiveKeyID,
		Extensions: []setupapply.BackupExtension{{Name: "postgis", Version: "3.4"}, {Name: "vector", Version: "0.8"}}}
}

func restoreTestFiles(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	executable, err := os.CreateTemp(t.TempDir(), "executable-")
	if err != nil {
		t.Fatal(err)
	}
	archive, err := os.CreateTemp(t.TempDir(), "archive-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = executable.Close(); _ = archive.Close() })
	return executable, archive
}
