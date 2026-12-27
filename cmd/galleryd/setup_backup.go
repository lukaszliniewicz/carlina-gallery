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
	"syscall"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

const (
	setupBackupVersion        = 1
	defaultSetupBackupTimeout = 60 * time.Minute
	maximumSetupBackupTimeout = 90 * time.Minute
)

type setupBackupStatus string

const (
	setupBackupStatusInvalidInput setupBackupStatus = "setup_backup_invalid_input"
	setupBackupStatusConflict     setupBackupStatus = "setup_backup_conflict"
	setupBackupStatusUnsafe       setupBackupStatus = "setup_backup_unsafe"
	setupBackupStatusUnsupported  setupBackupStatus = "setup_backup_unsupported"
	setupBackupStatusUnavailable  setupBackupStatus = "setup_backup_unavailable"
	setupBackupStatusPending      setupBackupStatus = "setup_backup_pending_recovery"
	setupBackupStatusCompleted    setupBackupStatus = "setup_backup_completed"
)

type setupBackupDTO struct {
	Version  int                   `json:"version"`
	Status   setupBackupStatus     `json:"status"`
	BackupID string                `json:"backup_id,omitempty"`
	Stages   *setupBackupStagesDTO `json:"stages,omitempty"`
}

type setupBackupStagesDTO struct {
	Database  setupapply.BackupStageStatus `json:"database"`
	Files     setupapply.BackupStageStatus `json:"files"`
	Manifest  setupapply.BackupStageStatus `json:"manifest"`
	Receipt   setupapply.BackupStageStatus `json:"receipt"`
	Lifecycle setupapply.BackupStageStatus `json:"lifecycle"`
}

type setupBackupDependencies struct {
	newSignalScope func() (context.Context, context.CancelFunc)
	archiver       setupapply.BackupDatabaseArchiver
	backup         func(context.Context, string, setupapply.BackupDatabaseArchiver) (setupapply.BackupResult, error)
}

func runSetupBackup(args []string, stdout, stderr io.Writer) error {
	return runSetupBackupWithDependencies(args, stdout, stderr, setupBackupDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) {
			return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		},
		archiver: newSetupBackupDatabaseRunner(), backup: setupapply.BackupInstalled,
	})
}

func runSetupBackupWithDependencies(args []string, stdout, stderr io.Writer, dependencies setupBackupDependencies) error {
	if stdout == nil || stderr == nil || dependencies.newSignalScope == nil || dependencies.archiver == nil || dependencies.backup == nil {
		return setupapply.ErrUnavailable
	}
	flags := flag.NewFlagSet("galleryd setup backup", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	jsonOutput := setupApplyBoolFlag{}
	timeout := setupApplyDurationFlag{value: defaultSetupBackupTimeout}
	receiptPath := setupApplyStringFlag{}
	flags.Var(&receiptPath, "receipt-file", "absolute protected recovery-receipt destination outside the backup tree")
	flags.Var(&jsonOutput, "json", "write the closed result as JSON")
	flags.Var(&timeout, "timeout", "bounded overall backup timeout")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || !receiptPath.set || receiptPath.value == "" || timeout.value <= 0 || timeout.value > maximumSetupBackupTimeout {
		return writeSetupBackupFailure(stdout, jsonOutput.value, setupBackupStatusInvalidInput, setupapply.BackupResult{}, setupapply.ErrInvalidInput)
	}
	base, stop := dependencies.newSignalScope()
	if base == nil || stop == nil {
		return writeSetupBackupFailure(stdout, jsonOutput.value, setupBackupStatusUnavailable, setupapply.BackupResult{}, setupapply.ErrUnavailable)
	}
	defer stop()
	ctx, cancel := context.WithTimeout(base, timeout.value)
	defer cancel()
	result, err := dependencies.backup(ctx, receiptPath.value, dependencies.archiver)
	if err != nil {
		return writeSetupBackupFailure(stdout, jsonOutput.value, setupBackupStatusForError(err), result, setupBackupErrorForError(err))
	}
	stages, ok := setupBackupStages(result)
	if !ok {
		return writeSetupBackupFailure(stdout, jsonOutput.value, setupBackupStatusUnavailable, result, setupapply.ErrUnavailable)
	}
	return writeSetupBackupDTO(stdout, jsonOutput.value, setupBackupStatusCompleted, result.BackupID, &stages)
}

func setupBackupStages(result setupapply.BackupResult) (setupBackupStagesDTO, bool) {
	stages := setupBackupStagesDTO{Database: result.Database, Files: result.Files, Manifest: result.Manifest, Receipt: result.Receipt, Lifecycle: result.Lifecycle}
	for _, status := range []setupapply.BackupStageStatus{stages.Database, stages.Files, stages.Manifest, stages.Receipt, stages.Lifecycle} {
		if status != setupapply.BackupStageCompleted {
			return setupBackupStagesDTO{}, false
		}
	}
	return stages, backupDatabaseUUIDPattern.MatchString(result.BackupID)
}

func writeSetupBackupFailure(stdout io.Writer, jsonOutput bool, status setupBackupStatus, result setupapply.BackupResult, returned error) error {
	var stages *setupBackupStagesDTO
	if partial, ok := setupBackupPartialStages(result); ok {
		stages = &partial
	}
	if err := writeSetupBackupDTO(stdout, jsonOutput, status, result.BackupID, stages); err != nil {
		return err
	}
	return returned
}

func setupBackupPartialStages(result setupapply.BackupResult) (setupBackupStagesDTO, bool) {
	if result.BackupID == "" {
		return setupBackupStagesDTO{}, false
	}
	valid := func(status setupapply.BackupStageStatus) bool {
		return status == setupapply.BackupStageCompleted || status == setupapply.BackupStageNotApplicable
	}
	if !valid(result.Database) || !valid(result.Files) || !valid(result.Manifest) || !valid(result.Receipt) || !valid(result.Lifecycle) {
		return setupBackupStagesDTO{}, false
	}
	return setupBackupStagesDTO{Database: result.Database, Files: result.Files, Manifest: result.Manifest, Receipt: result.Receipt, Lifecycle: result.Lifecycle}, true
}

func writeSetupBackupDTO(stdout io.Writer, jsonOutput bool, status setupBackupStatus, backupID string, stages *setupBackupStagesDTO) error {
	if jsonOutput {
		if err := json.NewEncoder(stdout).Encode(setupBackupDTO{Version: setupBackupVersion, Status: status, BackupID: backupID, Stages: stages}); err != nil {
			return errors.New("write setup backup result")
		}
		return nil
	}
	if _, err := fmt.Fprintf(stdout, "setup backup: %s\n", status); err != nil {
		return errors.New("write setup backup result")
	}
	if backupID != "" {
		if _, err := fmt.Fprintf(stdout, "backup id: %s\n", backupID); err != nil {
			return errors.New("write setup backup result")
		}
	}
	if stages != nil {
		if _, err := fmt.Fprintf(stdout, "database: %s\nfiles: %s\nmanifest: %s\nreceipt: %s\nlifecycle: %s\n",
			stages.Database, stages.Files, stages.Manifest, stages.Receipt, stages.Lifecycle); err != nil {
			return errors.New("write setup backup result")
		}
	}
	return nil
}

func setupBackupStatusForError(err error) setupBackupStatus {
	switch {
	case errors.Is(err, setupapply.ErrInvalidInput):
		return setupBackupStatusInvalidInput
	case errors.Is(err, setupapply.ErrBackupConflict), errors.Is(err, setupapply.ErrConflict):
		return setupBackupStatusConflict
	case errors.Is(err, setupapply.ErrUnsafe):
		return setupBackupStatusUnsafe
	case errors.Is(err, setupapply.ErrUnsupported):
		return setupBackupStatusUnsupported
	case errors.Is(err, setupapply.ErrBackupPending):
		return setupBackupStatusPending
	default:
		return setupBackupStatusUnavailable
	}
}

func setupBackupErrorForError(err error) error {
	switch {
	case errors.Is(err, setupapply.ErrInvalidInput), errors.Is(err, setupapply.ErrBackupConflict), errors.Is(err, setupapply.ErrConflict),
		errors.Is(err, setupapply.ErrUnsafe), errors.Is(err, setupapply.ErrUnsupported), errors.Is(err, setupapply.ErrBackupPending):
		return err
	default:
		return setupapply.ErrUnavailable
	}
}
