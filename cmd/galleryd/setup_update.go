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
	setupUpdateVersion        = 2
	defaultSetupUpdateTimeout = 60 * time.Minute
	maximumSetupUpdateTimeout = 90 * time.Minute
)

type setupUpdateStatus string

const (
	setupUpdateStatusInvalidInput setupUpdateStatus = "setup_update_invalid_input"
	setupUpdateStatusConflict     setupUpdateStatus = "setup_update_conflict"
	setupUpdateStatusUnsafe       setupUpdateStatus = "setup_update_unsafe"
	setupUpdateStatusUnsupported  setupUpdateStatus = "setup_update_unsupported"
	setupUpdateStatusUnavailable  setupUpdateStatus = "setup_update_unavailable"
	setupUpdateStatusCompleted    setupUpdateStatus = "setup_update_completed"
)

type setupUpdateDTO struct {
	Version          int                               `json:"version"`
	Status           setupUpdateStatus                 `json:"status"`
	Stages           *setupUpdateStagesDTO             `json:"stages,omitempty"`
	Checkpoint       setupDatabaseInitializeCheckpoint `json:"checkpoint,omitempty"`
	MigrationVersion uint32                            `json:"migration_version,omitempty"`
}

type setupUpdateStagesDTO struct {
	Release    setupapply.UpdateStageStatus `json:"release"`
	Media      setupapply.UpdateStageStatus `json:"media"`
	Activation setupapply.UpdateStageStatus `json:"activation"`
}

type setupUpdateDependencies struct {
	newSignalScope func() (context.Context, context.CancelFunc)
	apply          func(context.Context, string) (setupapply.UpdateResult, error)
}

func runSetupUpdate(args []string, stdout io.Writer, stderr io.Writer) error {
	return runSetupUpdateWithDependencies(args, stdout, stderr, setupUpdateDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) {
			return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		},
		apply: func(ctx context.Context, sourceDirectory string) (setupapply.UpdateResult, error) {
			runner := newSetupDatabaseInitializeRunner()
			result, err := setupapply.ApplyUpdate(ctx, sourceDirectory, runner)
			if err != nil {
				if reader, ok := runner.(interface {
					setupDatabaseInitializeDiagnostic() (setupDatabaseInitializeDiagnostic, bool)
				}); ok {
					if diagnostic, diagnosticOK := reader.setupDatabaseInitializeDiagnostic(); diagnosticOK {
						return result, &setupUpdateDiagnosticError{err: err, diagnostic: diagnostic}
					}
				}
			}
			return result, err
		},
	})
}

func runSetupUpdateWithDependencies(args []string, stdout io.Writer, stderr io.Writer, dependencies setupUpdateDependencies) error {
	if stdout == nil || stderr == nil || dependencies.newSignalScope == nil || dependencies.apply == nil {
		return setupapply.ErrUnavailable
	}
	flags := flag.NewFlagSet("galleryd setup update", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	jsonOutput := setupApplyBoolFlag{}
	releaseDirectory := setupApplyStringFlag{}
	timeout := setupApplyDurationFlag{value: defaultSetupUpdateTimeout}
	flags.Var(&jsonOutput, "json", "write the closed result as JSON")
	flags.Var(&releaseDirectory, "release-dir", "absolute unpacked signed release directory (required)")
	flags.Var(&timeout, "timeout", "bounded overall update timeout")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || !releaseDirectory.set || timeout.value <= 0 || timeout.value > maximumSetupUpdateTimeout {
		return writeSetupUpdateFailure(stdout, jsonOutput.value, setupUpdateStatusInvalidInput, setupapply.ErrInvalidInput)
	}
	if !filepath.IsAbs(releaseDirectory.value) || filepath.Clean(releaseDirectory.value) != releaseDirectory.value || releaseDirectory.value == "/" {
		return writeSetupUpdateFailure(stdout, jsonOutput.value, setupUpdateStatusInvalidInput, setupapply.ErrInvalidInput)
	}

	base, stop := dependencies.newSignalScope()
	if base == nil || stop == nil {
		return writeSetupUpdateFailure(stdout, jsonOutput.value, setupUpdateStatusUnavailable, setupapply.ErrUnavailable)
	}
	defer stop()
	ctx, cancel := context.WithTimeout(base, timeout.value)
	defer cancel()
	result, err := dependencies.apply(ctx, releaseDirectory.value)
	if err != nil {
		return writeSetupUpdateFailure(stdout, jsonOutput.value, setupUpdateStatusForError(err), setupUpdateDiagnosticSafeError(err))
	}
	return writeSetupUpdateResult(stdout, jsonOutput.value, result)
}

func writeSetupUpdateResult(stdout io.Writer, jsonOutput bool, result setupapply.UpdateResult) error {
	stages, ok := setupUpdateStages(result)
	if !ok {
		return writeSetupUpdateFailure(stdout, jsonOutput, setupUpdateStatusUnavailable, setupapply.ErrUnavailable)
	}
	return writeSetupUpdateDTO(stdout, jsonOutput, setupUpdateStatusCompleted, &stages, nil)
}

func writeSetupUpdateFailure(stdout io.Writer, jsonOutput bool, status setupUpdateStatus, result error) error {
	var diagnostic *setupDatabaseInitializeDiagnostic
	if value, ok := setupUpdateDiagnosticFromError(result); ok {
		diagnostic = &value
	}
	if err := writeSetupUpdateDTO(stdout, jsonOutput, status, nil, diagnostic); err != nil {
		return err
	}
	return result
}

func writeSetupUpdateDTO(stdout io.Writer, jsonOutput bool, status setupUpdateStatus, stages *setupUpdateStagesDTO, diagnostic *setupDatabaseInitializeDiagnostic) error {
	if jsonOutput {
		dto := setupUpdateDTO{Version: setupUpdateVersion, Status: status, Stages: stages}
		if diagnostic != nil && diagnostic.valid() && status == setupUpdateStatusUnavailable {
			dto.Checkpoint = diagnostic.Checkpoint
			dto.MigrationVersion = diagnostic.MigrationVersion
		}
		if err := json.NewEncoder(stdout).Encode(dto); err != nil {
			return errors.New("write setup update result")
		}
		return nil
	}
	if _, err := fmt.Fprintf(stdout, "setup update: %s\n", status); err != nil {
		return errors.New("write setup update result")
	}
	if stages != nil {
		if _, err := fmt.Fprintf(stdout, "release: %s\nmedia: %s\nactivation: %s\n", stages.Release, stages.Media, stages.Activation); err != nil {
			return errors.New("write setup update result")
		}
	}
	if diagnostic != nil && diagnostic.valid() && status == setupUpdateStatusUnavailable {
		if _, err := fmt.Fprintf(stdout, "checkpoint: %s\n", diagnostic.Checkpoint); err != nil {
			return errors.New("write setup update result")
		}
		if diagnostic.HasMigration {
			if _, err := fmt.Fprintf(stdout, "migration_version: %d\n", diagnostic.MigrationVersion); err != nil {
				return errors.New("write setup update result")
			}
		}
	}
	return nil
}

type setupUpdateDiagnosticError struct {
	err        error
	diagnostic setupDatabaseInitializeDiagnostic
}

func (err *setupUpdateDiagnosticError) Error() string { return setupapply.ErrUnavailable.Error() }

func (err *setupUpdateDiagnosticError) Unwrap() error { return err.err }

func setupUpdateDiagnosticFromError(value error) (setupDatabaseInitializeDiagnostic, bool) {
	var diagnosticError *setupUpdateDiagnosticError
	if !errors.As(value, &diagnosticError) || diagnosticError == nil || !diagnosticError.diagnostic.valid() {
		return setupDatabaseInitializeDiagnostic{}, false
	}
	return diagnosticError.diagnostic, true
}

func setupUpdateDiagnosticSafeError(value error) error {
	safe := setupUpdateErrorForError(value)
	if diagnostic, ok := setupUpdateDiagnosticFromError(value); ok {
		return &setupUpdateDiagnosticError{err: safe, diagnostic: diagnostic}
	}
	return safe
}

func setupUpdateStages(result setupapply.UpdateResult) (setupUpdateStagesDTO, bool) {
	stages := setupUpdateStagesDTO{Release: result.Release, Media: result.Media, Activation: result.Activation}
	for _, status := range []setupapply.UpdateStageStatus{stages.Release, stages.Media, stages.Activation} {
		switch status {
		case setupapply.UpdateStageNotApplicable, setupapply.UpdateStageCompleted, setupapply.UpdateStageUnchanged:
		default:
			return setupUpdateStagesDTO{}, false
		}
	}
	return stages, true
}

func setupUpdateStatusForError(err error) setupUpdateStatus {
	switch {
	case errors.Is(err, setupapply.ErrInvalidInput):
		return setupUpdateStatusInvalidInput
	case errors.Is(err, setupapply.ErrConflict):
		return setupUpdateStatusConflict
	case errors.Is(err, setupapply.ErrUnsafe):
		return setupUpdateStatusUnsafe
	case errors.Is(err, setupapply.ErrUnsupported):
		return setupUpdateStatusUnsupported
	default:
		return setupUpdateStatusUnavailable
	}
}

func setupUpdateErrorForError(err error) error {
	switch {
	case errors.Is(err, setupapply.ErrInvalidInput), errors.Is(err, setupapply.ErrConflict), errors.Is(err, setupapply.ErrUnsafe), errors.Is(err, setupapply.ErrUnsupported):
		return err
	default:
		return setupapply.ErrUnavailable
	}
}
