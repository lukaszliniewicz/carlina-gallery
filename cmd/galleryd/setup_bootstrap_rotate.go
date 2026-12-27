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
	setupBootstrapRotateVersion        = 1
	defaultSetupBootstrapRotateTimeout = 5 * time.Minute
	maximumSetupBootstrapRotateTimeout = 15 * time.Minute
)

type setupBootstrapRotateStatus string

const (
	setupBootstrapRotateStatusInvalidInput    setupBootstrapRotateStatus = "setup_bootstrap_rotate_invalid_input"
	setupBootstrapRotateStatusConflict        setupBootstrapRotateStatus = "setup_bootstrap_rotate_conflict"
	setupBootstrapRotateStatusUnsupported     setupBootstrapRotateStatus = "setup_bootstrap_rotate_unsupported"
	setupBootstrapRotateStatusUnavailable     setupBootstrapRotateStatus = "setup_bootstrap_rotate_unavailable"
	setupBootstrapRotateStatusPendingRecovery setupBootstrapRotateStatus = "setup_bootstrap_rotate_pending_recovery"
	setupBootstrapRotateStatusClosed          setupBootstrapRotateStatus = "setup_bootstrap_rotate_closed"
	setupBootstrapRotateStatusCompleted       setupBootstrapRotateStatus = "setup_bootstrap_rotate_completed"
)

type setupBootstrapRotateDTO struct {
	Version int                        `json:"version"`
	Status  setupBootstrapRotateStatus `json:"status"`
}

type setupBootstrapRotateDependencies struct {
	newSignalScope func() (context.Context, context.CancelFunc)
	rotate         func(context.Context) (setupapply.BootstrapProofResult, error)
}

func runSetupBootstrap(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("setup bootstrap requires a target; supported targets: rotate")
	}
	if args[0] != "rotate" {
		return fmt.Errorf("unsupported setup bootstrap target %q; supported targets: rotate", args[0])
	}
	return runSetupBootstrapRotateCommand(args[1:], stdout, stderr)
}

func runSetupBootstrapRotateCommand(args []string, stdout, stderr io.Writer) error {
	return runSetupBootstrapRotateWithDependencies(args, stdout, stderr, setupBootstrapRotateDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) {
			return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		},
		rotate: func(ctx context.Context) (setupapply.BootstrapProofResult, error) {
			return setupapply.RotateInstalledBootstrapProof(ctx, newSetupBootstrapIssueRunner())
		},
	})
}

func runSetupBootstrapRotateWithDependencies(args []string, stdout, stderr io.Writer, dependencies setupBootstrapRotateDependencies) error {
	if stdout == nil || stderr == nil || dependencies.newSignalScope == nil || dependencies.rotate == nil {
		return setupapply.ErrUnavailable
	}
	flags := flag.NewFlagSet("galleryd setup bootstrap rotate", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	confirmed := setupApplyBoolFlag{}
	jsonOutput := setupApplyBoolFlag{}
	timeout := setupApplyDurationFlag{value: defaultSetupBootstrapRotateTimeout}
	flags.Var(&confirmed, "yes", "confirm invalidation of outstanding bootstrap proofs and claims")
	flags.Var(&jsonOutput, "json", "write the closed result as JSON")
	flags.Var(&timeout, "timeout", "bounded overall rotation timeout")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || !confirmed.set || !confirmed.value || timeout.value <= 0 || timeout.value > maximumSetupBootstrapRotateTimeout {
		return writeSetupBootstrapRotateFailure(stdout, jsonOutput.value, setupBootstrapRotateStatusInvalidInput, setupapply.ErrInvalidInput)
	}
	base, stop := dependencies.newSignalScope()
	if base == nil || stop == nil {
		return writeSetupBootstrapRotateFailure(stdout, jsonOutput.value, setupBootstrapRotateStatusUnavailable, setupapply.ErrUnavailable)
	}
	defer stop()
	ctx, cancel := context.WithTimeout(base, timeout.value)
	defer cancel()
	result, err := dependencies.rotate(ctx)
	if err != nil {
		status := setupBootstrapRotateStatusForError(err)
		return writeSetupBootstrapRotateFailure(stdout, jsonOutput.value, status, setupBootstrapRotateErrorForError(err))
	}
	switch result.Status {
	case setupapply.BootstrapProofStatusCreated:
		return writeSetupBootstrapRotateDTO(stdout, jsonOutput.value, setupBootstrapRotateStatusCompleted)
	case setupapply.BootstrapProofStatusClosed:
		return writeSetupBootstrapRotateDTO(stdout, jsonOutput.value, setupBootstrapRotateStatusClosed)
	default:
		return writeSetupBootstrapRotateFailure(stdout, jsonOutput.value, setupBootstrapRotateStatusUnavailable, setupapply.ErrUnavailable)
	}
}

func writeSetupBootstrapRotateFailure(stdout io.Writer, jsonOutput bool, status setupBootstrapRotateStatus, result error) error {
	if err := writeSetupBootstrapRotateDTO(stdout, jsonOutput, status); err != nil {
		return err
	}
	return result
}

func writeSetupBootstrapRotateDTO(stdout io.Writer, jsonOutput bool, status setupBootstrapRotateStatus) error {
	if jsonOutput {
		if err := json.NewEncoder(stdout).Encode(setupBootstrapRotateDTO{Version: setupBootstrapRotateVersion, Status: status}); err != nil {
			return errors.New("write setup bootstrap rotation result")
		}
		return nil
	}
	if _, err := fmt.Fprintf(stdout, "setup bootstrap rotate: %s\n", status); err != nil {
		return errors.New("write setup bootstrap rotation result")
	}
	return nil
}

func setupBootstrapRotateStatusForError(err error) setupBootstrapRotateStatus {
	switch {
	case errors.Is(err, setupapply.ErrInvalidInput):
		return setupBootstrapRotateStatusInvalidInput
	case errors.Is(err, setupapply.ErrConflict):
		return setupBootstrapRotateStatusConflict
	case errors.Is(err, setupapply.ErrUnsupported):
		return setupBootstrapRotateStatusUnsupported
	case errors.Is(err, setupapply.ErrBootstrapPending):
		return setupBootstrapRotateStatusPendingRecovery
	default:
		return setupBootstrapRotateStatusUnavailable
	}
}

func setupBootstrapRotateErrorForError(err error) error {
	switch {
	case errors.Is(err, setupapply.ErrInvalidInput), errors.Is(err, setupapply.ErrConflict), errors.Is(err, setupapply.ErrUnsupported), errors.Is(err, setupapply.ErrBootstrapPending):
		return err
	default:
		return setupapply.ErrUnavailable
	}
}
