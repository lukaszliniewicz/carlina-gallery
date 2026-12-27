package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

type setupRestoreControllerStub struct{}

func (setupRestoreControllerStub) RestoreDatabase(context.Context, setup.InstallationDocument, *os.File, *os.File, setupapply.BackupManifest) (setupapply.RestoreDatabaseResult, error) {
	return setupapply.RestoreDatabaseResult{}, nil
}

func (setupRestoreControllerStub) PromoteDatabase(context.Context, setup.InstallationDocument, *os.File, *os.File, setupapply.BackupManifest) (setupapply.RestoreDatabasePromotionResult, error) {
	return setupapply.RestoreDatabasePromotionResult{}, nil
}

type setupCleanRestoreControllerStub struct{}

func (setupCleanRestoreControllerStub) EnsureCleanRestoreRole(context.Context, setup.InstallationDocument) error {
	return nil
}

func (setupCleanRestoreControllerStub) RestoreDatabase(context.Context, setup.InstallationDocument, *os.File, *os.File, setupapply.BackupManifest) (setupapply.RestoreDatabaseResult, error) {
	return setupapply.RestoreDatabaseResult{}, nil
}

func (setupCleanRestoreControllerStub) PromoteCleanDatabase(context.Context, setup.InstallationDocument, *os.File, *os.File, setupapply.BackupManifest) (setupapply.RestoreDatabasePromotionResult, error) {
	return setupapply.RestoreDatabasePromotionResult{}, nil
}

type setupRestoreProofIssuerStub struct{}

func (setupRestoreProofIssuerStub) IssueBootstrapProof(context.Context, setup.InstallationDocument, *os.File, *os.File) (setupapply.BootstrapProofIssueResult, error) {
	return setupapply.BootstrapProofIssueResult{}, nil
}

func (setupRestoreProofIssuerStub) VerifyBootstrapProof(context.Context, setup.InstallationDocument, *os.File, *os.File) (setupapply.BootstrapProofVerificationResult, error) {
	return setupapply.BootstrapProofVerificationResult{}, nil
}

func setupRestoreCompletedResult() setupapply.RestoreResult {
	return setupapply.RestoreResult{
		BackupID:  "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
		Database:  setupapply.RestoreStageCompleted,
		Files:     setupapply.RestoreStageCompleted,
		Release:   setupapply.RestoreStageCompleted,
		Lifecycle: setupapply.RestoreStageCompleted,
	}
}

func TestSetupRestoreRejectsInvalidOrMutuallyExclusiveModesBeforeCallbacks(t *testing.T) {
	callbacks := 0
	dependencies := setupRestoreDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) {
			callbacks++
			return context.WithCancel(context.Background())
		},
		installedController: setupRestoreControllerStub{},
		restoreInstalled: func(context.Context, string, string, setupapply.BackupDatabaseController) (setupapply.RestoreResult, error) {
			callbacks++
			return setupapply.RestoreResult{}, nil
		},
		cleanController: setupCleanRestoreControllerStub{},
		restoreCleanHost: func(context.Context, string, string, string, setupapply.CleanRestoreDatabaseController, setupapply.BootstrapProofIssuer) (setupapply.RestoreResult, error) {
			callbacks++
			return setupapply.RestoreResult{}, nil
		},
		issuer: setupRestoreProofIssuerStub{},
	}
	for _, args := range [][]string{
		nil,
		{"--backup-dir", "/backup", "--receipt-file", "/receipt"},
		{"--backup-dir", "/backup", "--receipt-file", "/receipt", "--yes", "trailing"},
		{"--backup-dir", "/backup", "--receipt-file", "/receipt", "--yes", "--timeout", "0s"},
		{"--backup-dir", "/backup", "--backup-dir", "/other", "--receipt-file", "/receipt", "--yes"},
		{"--backup-dir", "/backup", "--receipt-file", "/receipt", "--yes", "--clean-host", "--clean-host"},
		{"--backup-dir", "/backup", "--receipt-file", "/receipt", "--yes", "--release-dir", "/private/release"},
		{"--backup-dir", "/backup", "--receipt-file", "/receipt", "--yes", "--clean-host"},
		{"--backup-dir", "/backup", "--receipt-file", "/receipt", "--yes", "--clean-host", "--release-dir", "relative"},
		{"--backup-dir", "/backup", "--receipt-file", "/receipt", "--yes", "--clean-host", "--release-dir", "/private/../release"},
		{"--backup-dir", "/backup", "--receipt-file", "/receipt", "--yes", "--clean-host", "--release-dir", "/"},
		{"--backup-dir", "/backup", "--receipt-file", "/receipt", "--yes", "--clean-host=false", "--release-dir", "/private/release"},
	} {
		var stdout bytes.Buffer
		err := runSetupRestoreWithDependencies(args, &stdout, &bytes.Buffer{}, dependencies)
		if !errors.Is(err, setupapply.ErrInvalidInput) || callbacks != 0 || !strings.Contains(stdout.String(), "setup_restore_invalid_input") ||
			strings.Contains(stdout.String(), "/backup") || strings.Contains(stdout.String(), "/receipt") || strings.Contains(stdout.String(), "/private") {
			t.Fatalf("args=%q error/callbacks/output=%v/%d/%q", args, err, callbacks, stdout.String())
		}
	}
}

func TestSetupRestoreRoutesInstalledModeWithoutCleanDependencies(t *testing.T) {
	installedController := &setupRestoreControllerStub{}
	installedCalls := 0
	dependencies := setupRestoreDependencies{
		newSignalScope:      func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		installedController: installedController,
		restoreInstalled: func(ctx context.Context, bundle, receipt string, controller setupapply.BackupDatabaseController) (setupapply.RestoreResult, error) {
			installedCalls++
			if ctx == nil || bundle != "/backup" || receipt != "/receipt" || controller != installedController {
				t.Fatalf("installed route=%v/%q/%q/%T", ctx, bundle, receipt, controller)
			}
			return setupRestoreCompletedResult(), nil
		},
	}
	var stdout bytes.Buffer
	if err := runSetupRestoreWithDependencies([]string{"--backup-dir", "/backup", "--receipt-file", "/receipt", "--yes"}, &stdout, &bytes.Buffer{}, dependencies); err != nil {
		t.Fatal(err)
	}
	if installedCalls != 1 || !strings.Contains(stdout.String(), "setup_restore_completed") || strings.Contains(stdout.String(), "/backup") || strings.Contains(stdout.String(), "/receipt") {
		t.Fatalf("calls/output=%d/%q", installedCalls, stdout.String())
	}
}

func TestSetupRestoreRoutesCleanHostWithSealedDependencies(t *testing.T) {
	cleanController := &setupCleanRestoreControllerStub{}
	issuer := &setupRestoreProofIssuerStub{}
	installedCalls := 0
	cleanCalls := 0
	dependencies := setupRestoreDependencies{
		newSignalScope:      func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		installedController: setupRestoreControllerStub{},
		restoreInstalled: func(context.Context, string, string, setupapply.BackupDatabaseController) (setupapply.RestoreResult, error) {
			installedCalls++
			return setupapply.RestoreResult{}, errors.New("unexpected installed restore")
		},
		cleanController: cleanController,
		restoreCleanHost: func(ctx context.Context, bundle, receipt, release string, controller setupapply.CleanRestoreDatabaseController, receivedIssuer setupapply.BootstrapProofIssuer) (setupapply.RestoreResult, error) {
			cleanCalls++
			if ctx == nil || bundle != "/backup" || receipt != "/receipt" || release != "/private/release" || controller != cleanController || receivedIssuer != issuer {
				t.Fatalf("clean route=%v/%q/%q/%q/%T/%T", ctx, bundle, receipt, release, controller, receivedIssuer)
			}
			return setupRestoreCompletedResult(), nil
		},
		issuer: issuer,
	}
	var stdout bytes.Buffer
	args := []string{"--clean-host", "--release-dir", "/private/release", "--backup-dir", "/backup", "--receipt-file", "/receipt", "--yes", "--json"}
	if err := runSetupRestoreWithDependencies(args, &stdout, &bytes.Buffer{}, dependencies); err != nil {
		t.Fatal(err)
	}
	var dto setupRestoreDTO
	if json.Unmarshal(stdout.Bytes(), &dto) != nil || dto.Version != setupRestoreVersion || dto.Status != setupRestoreStatusCompleted || dto.BackupID != setupRestoreCompletedResult().BackupID || dto.Stages == nil ||
		installedCalls != 0 || cleanCalls != 1 || strings.Contains(stdout.String(), "/private") || strings.Contains(stdout.String(), "/backup") || strings.Contains(stdout.String(), "/receipt") {
		t.Fatalf("DTO/calls/output=%#v/%d/%d/%q", dto, installedCalls, cleanCalls, stdout.String())
	}
}

func TestSetupRestoreReportsBootstrapPendingAndRedactsUnexpectedFailure(t *testing.T) {
	result := setupRestoreCompletedResult()
	dependencies := setupRestoreDependencies{
		newSignalScope:      func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		installedController: setupRestoreControllerStub{},
		restoreInstalled: func(context.Context, string, string, setupapply.BackupDatabaseController) (setupapply.RestoreResult, error) {
			return result, setupapply.ErrRestorePending
		},
		cleanController: setupCleanRestoreControllerStub{},
		restoreCleanHost: func(context.Context, string, string, string, setupapply.CleanRestoreDatabaseController, setupapply.BootstrapProofIssuer) (setupapply.RestoreResult, error) {
			return result, setupapply.ErrBootstrapPending
		},
		issuer: setupRestoreProofIssuerStub{},
	}
	var stdout bytes.Buffer
	installedArgs := []string{"--backup-dir", "/backup", "--receipt-file", "/receipt", "--yes", "--json"}
	err := runSetupRestoreWithDependencies(installedArgs, &stdout, &bytes.Buffer{}, dependencies)
	if !errors.Is(err, setupapply.ErrRestorePending) || !strings.Contains(stdout.String(), "setup_restore_pending_recovery") || strings.Contains(stdout.String(), "/backup") || strings.Contains(stdout.String(), "/receipt") {
		t.Fatalf("pending=%v/%q", err, stdout.String())
	}
	stdout.Reset()
	cleanArgs := []string{"--clean-host", "--release-dir", "/private/release", "--backup-dir", "/backup", "--receipt-file", "/receipt", "--yes", "--json"}
	err = runSetupRestoreWithDependencies(cleanArgs, &stdout, &bytes.Buffer{}, dependencies)
	if !errors.Is(err, setupapply.ErrBootstrapPending) || !strings.Contains(stdout.String(), "setup_restore_pending_recovery") || strings.Contains(stdout.String(), "/private") ||
		strings.Contains(stdout.String(), "/backup") || strings.Contains(stdout.String(), "/receipt") {
		t.Fatalf("bootstrap pending=%v/%q", err, stdout.String())
	}
	dependencies.restoreCleanHost = func(context.Context, string, string, string, setupapply.CleanRestoreDatabaseController, setupapply.BootstrapProofIssuer) (setupapply.RestoreResult, error) {
		return setupapply.RestoreResult{}, errors.New("private database /secret")
	}
	stdout.Reset()
	err = runSetupRestoreWithDependencies(cleanArgs, &stdout, &bytes.Buffer{}, dependencies)
	if !errors.Is(err, setupapply.ErrUnavailable) || strings.Contains(stdout.String(), "private") || strings.Contains(stdout.String(), "/secret") ||
		strings.Contains(stdout.String(), "/backup") || strings.Contains(stdout.String(), "/receipt") {
		t.Fatalf("unexpected failure=%v/%q", err, stdout.String())
	}
}

func TestSetupRestoreFailsClosedForMissingModeDependencies(t *testing.T) {
	base := setupRestoreDependencies{
		newSignalScope:      func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		installedController: setupRestoreControllerStub{},
		restoreInstalled: func(context.Context, string, string, setupapply.BackupDatabaseController) (setupapply.RestoreResult, error) {
			return setupRestoreCompletedResult(), nil
		},
		cleanController: setupCleanRestoreControllerStub{},
		restoreCleanHost: func(context.Context, string, string, string, setupapply.CleanRestoreDatabaseController, setupapply.BootstrapProofIssuer) (setupapply.RestoreResult, error) {
			return setupRestoreCompletedResult(), nil
		},
		issuer: setupRestoreProofIssuerStub{},
	}
	tests := []struct {
		name string
		args []string
		edit func(*setupRestoreDependencies)
	}{
		{name: "installed controller", args: []string{"--backup-dir", "/backup", "--receipt-file", "/receipt", "--yes"}, edit: func(dependencies *setupRestoreDependencies) { dependencies.installedController = nil }},
		{name: "installed callback", args: []string{"--backup-dir", "/backup", "--receipt-file", "/receipt", "--yes"}, edit: func(dependencies *setupRestoreDependencies) { dependencies.restoreInstalled = nil }},
		{name: "clean controller", args: []string{"--clean-host", "--release-dir", "/private/release", "--backup-dir", "/backup", "--receipt-file", "/receipt", "--yes"}, edit: func(dependencies *setupRestoreDependencies) { dependencies.cleanController = nil }},
		{name: "clean callback", args: []string{"--clean-host", "--release-dir", "/private/release", "--backup-dir", "/backup", "--receipt-file", "/receipt", "--yes"}, edit: func(dependencies *setupRestoreDependencies) { dependencies.restoreCleanHost = nil }},
		{name: "clean issuer", args: []string{"--clean-host", "--release-dir", "/private/release", "--backup-dir", "/backup", "--receipt-file", "/receipt", "--yes"}, edit: func(dependencies *setupRestoreDependencies) { dependencies.issuer = nil }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			dependencies := base
			test.edit(&dependencies)
			var stdout bytes.Buffer
			err := runSetupRestoreWithDependencies(test.args, &stdout, &bytes.Buffer{}, dependencies)
			if !errors.Is(err, setupapply.ErrUnavailable) || !strings.Contains(stdout.String(), "setup_restore_unavailable") {
				t.Fatalf("error/output=%v/%q", err, stdout.String())
			}
		})
	}
}
