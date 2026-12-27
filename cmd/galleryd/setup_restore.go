package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

const (
	setupRestoreVersion        = 1
	defaultSetupRestoreTimeout = 90 * time.Minute
	maximumSetupRestoreTimeout = 120 * time.Minute
)

type setupRestoreStatus string

const (
	setupRestoreStatusInvalidInput setupRestoreStatus = "setup_restore_invalid_input"
	setupRestoreStatusConflict     setupRestoreStatus = "setup_restore_conflict"
	setupRestoreStatusUnsafe       setupRestoreStatus = "setup_restore_unsafe"
	setupRestoreStatusUnsupported  setupRestoreStatus = "setup_restore_unsupported"
	setupRestoreStatusUnavailable  setupRestoreStatus = "setup_restore_unavailable"
	setupRestoreStatusPending      setupRestoreStatus = "setup_restore_pending_recovery"
	setupRestoreStatusCompleted    setupRestoreStatus = "setup_restore_completed"
)

type setupRestoreDTO struct {
	Version  int                    `json:"version"`
	Status   setupRestoreStatus     `json:"status"`
	BackupID string                 `json:"backup_id,omitempty"`
	Stages   *setupRestoreStagesDTO `json:"stages,omitempty"`
}

type setupRestoreStagesDTO struct {
	Database  setupapply.RestoreStageStatus `json:"database"`
	Files     setupapply.RestoreStageStatus `json:"files"`
	Release   setupapply.RestoreStageStatus `json:"release"`
	Lifecycle setupapply.RestoreStageStatus `json:"lifecycle"`
}

type setupRestoreDependencies struct {
	newSignalScope      func() (context.Context, context.CancelFunc)
	installedController setupapply.BackupDatabaseController
	restoreInstalled    func(context.Context, string, string, setupapply.BackupDatabaseController) (setupapply.RestoreResult, error)
	cleanController     setupapply.CleanRestoreDatabaseController
	restoreCleanHost    func(context.Context, string, string, string, setupapply.CleanRestoreDatabaseController, setupapply.BootstrapProofIssuer) (setupapply.RestoreResult, error)
	issuer              setupapply.BootstrapProofIssuer
}

func runSetupRestore(args []string, stdout, stderr io.Writer) error {
	return runSetupRestoreWithDependencies(args, stdout, stderr, setupRestoreDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) {
			return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		},
		installedController: newSetupRestoreDatabaseRunner(),
		restoreInstalled:    setupapply.RestoreInstalled,
		cleanController:     newSetupCleanRestoreDatabaseRunner(),
		restoreCleanHost:    setupapply.RestoreCleanHost,
		issuer:              newSetupBootstrapIssueRunner(),
	})
}

func runSetupRestoreWithDependencies(args []string, stdout, stderr io.Writer, dependencies setupRestoreDependencies) error {
	if stdout == nil || stderr == nil || dependencies.newSignalScope == nil {
		return setupapply.ErrUnavailable
	}
	flags := flag.NewFlagSet("galleryd setup restore", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	jsonOutput := setupApplyBoolFlag{}
	confirmed := setupApplyBoolFlag{}
	cleanHost := setupApplyBoolFlag{}
	bundlePath := setupApplyStringFlag{}
	receiptPath := setupApplyStringFlag{}
	releaseDirectory := setupApplyStringFlag{}
	timeout := setupApplyDurationFlag{value: defaultSetupRestoreTimeout}
	flags.Var(&bundlePath, "backup-dir", "absolute protected backup bundle")
	flags.Var(&receiptPath, "receipt-file", "absolute independently preserved recovery receipt")
	flags.Var(&releaseDirectory, "release-dir", "absolute canonical signed release directory (required with --clean-host)")
	flags.Var(&cleanHost, "clean-host", "restore onto a clean host with no installed Carlina release")
	flags.Var(&confirmed, "yes", "confirm the restore operation")
	flags.Var(&jsonOutput, "json", "write the closed result as JSON")
	flags.Var(&timeout, "timeout", "bounded overall restore timeout")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || !bundlePath.set || bundlePath.value == "" || !receiptPath.set || receiptPath.value == "" ||
		!confirmed.set || !confirmed.value || timeout.value <= 0 || timeout.value > maximumSetupRestoreTimeout {
		return writeSetupRestoreFailure(stdout, jsonOutput.value, setupRestoreStatusInvalidInput, setupapply.RestoreResult{}, setupapply.ErrInvalidInput)
	}
	if cleanHost.value {
		if !releaseDirectory.set || !validSetupRestoreCleanReleaseDirectory(releaseDirectory.value) {
			return writeSetupRestoreFailure(stdout, jsonOutput.value, setupRestoreStatusInvalidInput, setupapply.RestoreResult{}, setupapply.ErrInvalidInput)
		}
	} else if releaseDirectory.set {
		return writeSetupRestoreFailure(stdout, jsonOutput.value, setupRestoreStatusInvalidInput, setupapply.RestoreResult{}, setupapply.ErrInvalidInput)
	}
	if cleanHost.value {
		if dependencies.cleanController == nil || dependencies.restoreCleanHost == nil || dependencies.issuer == nil {
			return writeSetupRestoreFailure(stdout, jsonOutput.value, setupRestoreStatusUnavailable, setupapply.RestoreResult{}, setupapply.ErrUnavailable)
		}
	} else if dependencies.installedController == nil || dependencies.restoreInstalled == nil {
		return writeSetupRestoreFailure(stdout, jsonOutput.value, setupRestoreStatusUnavailable, setupapply.RestoreResult{}, setupapply.ErrUnavailable)
	}
	base, stop := dependencies.newSignalScope()
	if base == nil || stop == nil {
		return writeSetupRestoreFailure(stdout, jsonOutput.value, setupRestoreStatusUnavailable, setupapply.RestoreResult{}, setupapply.ErrUnavailable)
	}
	defer stop()
	ctx, cancel := context.WithTimeout(base, timeout.value)
	defer cancel()
	var (
		result setupapply.RestoreResult
		err    error
	)
	if cleanHost.value {
		result, err = dependencies.restoreCleanHost(ctx, bundlePath.value, receiptPath.value, releaseDirectory.value, dependencies.cleanController, dependencies.issuer)
	} else {
		result, err = dependencies.restoreInstalled(ctx, bundlePath.value, receiptPath.value, dependencies.installedController)
	}
	if err != nil {
		return writeSetupRestoreFailure(stdout, jsonOutput.value, setupRestoreStatusForError(err), result, setupRestoreErrorForError(err))
	}
	stages, ok := setupRestoreStages(result)
	if !ok {
		return writeSetupRestoreFailure(stdout, jsonOutput.value, setupRestoreStatusUnavailable, result, setupapply.ErrUnavailable)
	}
	return writeSetupRestoreDTO(stdout, jsonOutput.value, setupRestoreStatusCompleted, result.BackupID, &stages)
}

func validSetupRestoreCleanReleaseDirectory(value string) bool {
	return filepath.IsAbs(value) && filepath.Clean(value) == value && value != "/"
}

func setupRestoreStages(result setupapply.RestoreResult) (setupRestoreStagesDTO, bool) {
	stages := setupRestoreStagesDTO{Database: result.Database, Files: result.Files, Release: result.Release, Lifecycle: result.Lifecycle}
	for _, status := range []setupapply.RestoreStageStatus{stages.Database, stages.Files, stages.Release, stages.Lifecycle} {
		if status != setupapply.RestoreStageCompleted {
			return setupRestoreStagesDTO{}, false
		}
	}
	return stages, backupDatabaseUUIDPattern.MatchString(result.BackupID)
}

func writeSetupRestoreFailure(stdout io.Writer, jsonOutput bool, status setupRestoreStatus, result setupapply.RestoreResult, returned error) error {
	var stages *setupRestoreStagesDTO
	if result.BackupID != "" {
		partial := setupRestoreStagesDTO{Database: result.Database, Files: result.Files, Release: result.Release, Lifecycle: result.Lifecycle}
		stages = &partial
	}
	if err := writeSetupRestoreDTO(stdout, jsonOutput, status, result.BackupID, stages); err != nil {
		return err
	}
	return returned
}

func writeSetupRestoreDTO(stdout io.Writer, jsonOutput bool, status setupRestoreStatus, backupID string, stages *setupRestoreStagesDTO) error {
	if jsonOutput {
		if err := json.NewEncoder(stdout).Encode(setupRestoreDTO{Version: setupRestoreVersion, Status: status, BackupID: backupID, Stages: stages}); err != nil {
			return errors.New("write setup restore result")
		}
		return nil
	}
	if _, err := fmt.Fprintf(stdout, "setup restore: %s\n", status); err != nil {
		return errors.New("write setup restore result")
	}
	if backupID != "" {
		_, _ = fmt.Fprintf(stdout, "backup id: %s\n", backupID)
	}
	return nil
}

func setupRestoreStatusForError(err error) setupRestoreStatus {
	switch {
	case errors.Is(err, setupapply.ErrInvalidInput):
		return setupRestoreStatusInvalidInput
	case errors.Is(err, setupapply.ErrRestoreConflict), errors.Is(err, setupapply.ErrBackupConflict), errors.Is(err, setupapply.ErrConflict):
		return setupRestoreStatusConflict
	case errors.Is(err, setupapply.ErrUnsafe):
		return setupRestoreStatusUnsafe
	case errors.Is(err, setupapply.ErrUnsupported):
		return setupRestoreStatusUnsupported
	case errors.Is(err, setupapply.ErrRestorePending), errors.Is(err, setupapply.ErrBackupPending), errors.Is(err, setupapply.ErrBootstrapPending):
		return setupRestoreStatusPending
	default:
		return setupRestoreStatusUnavailable
	}
}

func setupRestoreErrorForError(err error) error {
	switch {
	case errors.Is(err, setupapply.ErrInvalidInput), errors.Is(err, setupapply.ErrRestoreConflict), errors.Is(err, setupapply.ErrBackupConflict),
		errors.Is(err, setupapply.ErrConflict), errors.Is(err, setupapply.ErrUnsafe), errors.Is(err, setupapply.ErrUnsupported),
		errors.Is(err, setupapply.ErrRestorePending), errors.Is(err, setupapply.ErrBackupPending), errors.Is(err, setupapply.ErrBootstrapPending):
		return err
	default:
		return setupapply.ErrUnavailable
	}
}
