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
	setupUninstallVersion        = 1
	defaultSetupUninstallTimeout = 15 * time.Minute
	maximumSetupUninstallTimeout = 60 * time.Minute
)

type setupUninstallStatus string

const (
	setupUninstallStatusInvalidInput setupUninstallStatus = "setup_uninstall_invalid_input"
	setupUninstallStatusConflict     setupUninstallStatus = "setup_uninstall_conflict"
	setupUninstallStatusUnsafe       setupUninstallStatus = "setup_uninstall_unsafe"
	setupUninstallStatusUnsupported  setupUninstallStatus = "setup_uninstall_unsupported"
	setupUninstallStatusUnavailable  setupUninstallStatus = "setup_uninstall_unavailable"
	setupUninstallStatusCompleted    setupUninstallStatus = "setup_uninstall_completed"
)

var setupUninstallRetainedClasses = []string{
	"configuration",
	"credential_keys",
	"database_and_role",
	"managed_originals",
	"derivatives_and_staging",
	"quarantine",
	"backups",
	"service_identity",
}

type setupUninstallDTO struct {
	Version   int                        `json:"version"`
	Status    setupUninstallStatus       `json:"status"`
	Artifacts setupapply.UninstallStatus `json:"artifacts,omitempty"`
	Retained  []string                   `json:"retained,omitempty"`
}

type setupUninstallDependencies struct {
	newSignalScope func() (context.Context, context.CancelFunc)
	uninstall      func(context.Context) (setupapply.UninstallResult, error)
}

func runSetupUninstall(args []string, stdout, stderr io.Writer) error {
	return runSetupUninstallWithDependencies(args, stdout, stderr, setupUninstallDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) {
			return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		},
		uninstall: setupapply.UninstallDefault,
	})
}

func runSetupUninstallWithDependencies(args []string, stdout, stderr io.Writer, dependencies setupUninstallDependencies) error {
	if stdout == nil || stderr == nil || dependencies.newSignalScope == nil || dependencies.uninstall == nil {
		return setupapply.ErrUnavailable
	}
	flags := flag.NewFlagSet("galleryd setup uninstall", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	jsonOutput := setupApplyBoolFlag{}
	confirmed := setupApplyBoolFlag{}
	timeout := setupApplyDurationFlag{value: defaultSetupUninstallTimeout}
	flags.Var(&confirmed, "yes", "confirm removal of fixed runtime artifacts")
	flags.Var(&jsonOutput, "json", "write the closed result as JSON")
	flags.Var(&timeout, "timeout", "bounded overall uninstall timeout")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || !confirmed.set || !confirmed.value || timeout.value <= 0 || timeout.value > maximumSetupUninstallTimeout {
		return writeSetupUninstallFailure(stdout, jsonOutput.value, setupUninstallStatusInvalidInput, setupapply.ErrInvalidInput)
	}
	base, stop := dependencies.newSignalScope()
	if base == nil || stop == nil {
		return writeSetupUninstallFailure(stdout, jsonOutput.value, setupUninstallStatusUnavailable, setupapply.ErrUnavailable)
	}
	defer stop()
	ctx, cancel := context.WithTimeout(base, timeout.value)
	defer cancel()
	result, err := dependencies.uninstall(ctx)
	if err != nil {
		return writeSetupUninstallFailure(stdout, jsonOutput.value, setupUninstallStatusForError(err), setupUninstallErrorForError(err))
	}
	if result.Status != setupapply.UninstallStatusCompleted && result.Status != setupapply.UninstallStatusUnchanged {
		return writeSetupUninstallFailure(stdout, jsonOutput.value, setupUninstallStatusUnavailable, setupapply.ErrUnavailable)
	}
	return writeSetupUninstallDTO(stdout, jsonOutput.value, setupUninstallStatusCompleted, result.Status, setupUninstallRetainedClasses)
}

func writeSetupUninstallFailure(stdout io.Writer, jsonOutput bool, status setupUninstallStatus, result error) error {
	if err := writeSetupUninstallDTO(stdout, jsonOutput, status, "", nil); err != nil {
		return err
	}
	return result
}

func writeSetupUninstallDTO(stdout io.Writer, jsonOutput bool, status setupUninstallStatus, artifacts setupapply.UninstallStatus, retained []string) error {
	if jsonOutput {
		if err := json.NewEncoder(stdout).Encode(setupUninstallDTO{Version: setupUninstallVersion, Status: status, Artifacts: artifacts, Retained: append([]string(nil), retained...)}); err != nil {
			return errors.New("write setup uninstall result")
		}
		return nil
	}
	if _, err := fmt.Fprintf(stdout, "setup uninstall: %s\n", status); err != nil {
		return errors.New("write setup uninstall result")
	}
	if artifacts != "" {
		if _, err := fmt.Fprintf(stdout, "artifacts: %s\nretained: configuration, credential keys, database and role, managed originals, derivatives and staging, quarantine, backups, service identity\n", artifacts); err != nil {
			return errors.New("write setup uninstall result")
		}
	}
	return nil
}

func setupUninstallStatusForError(err error) setupUninstallStatus {
	switch {
	case errors.Is(err, setupapply.ErrInvalidInput):
		return setupUninstallStatusInvalidInput
	case errors.Is(err, setupapply.ErrConflict):
		return setupUninstallStatusConflict
	case errors.Is(err, setupapply.ErrUnsafe):
		return setupUninstallStatusUnsafe
	case errors.Is(err, setupapply.ErrUnsupported):
		return setupUninstallStatusUnsupported
	default:
		return setupUninstallStatusUnavailable
	}
}

func setupUninstallErrorForError(err error) error {
	switch {
	case errors.Is(err, setupapply.ErrInvalidInput), errors.Is(err, setupapply.ErrConflict), errors.Is(err, setupapply.ErrUnsafe), errors.Is(err, setupapply.ErrUnsupported):
		return err
	default:
		return setupapply.ErrUnavailable
	}
}
