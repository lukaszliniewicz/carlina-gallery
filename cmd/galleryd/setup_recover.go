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
	setupRecoveryVersion        = 1
	defaultSetupRecoveryTimeout = 15 * time.Minute
	maximumSetupRecoveryTimeout = 30 * time.Minute
)

type setupRecoveryStatus string

const (
	setupRecoveryStatusInvalidInput setupRecoveryStatus = "setup_recovery_invalid_input"
	setupRecoveryStatusConflict     setupRecoveryStatus = "setup_recovery_conflict"
	setupRecoveryStatusUnsafe       setupRecoveryStatus = "setup_recovery_unsafe"
	setupRecoveryStatusUnsupported  setupRecoveryStatus = "setup_recovery_unsupported"
	setupRecoveryStatusUnavailable  setupRecoveryStatus = "setup_recovery_unavailable"
	setupRecoveryStatusCompleted    setupRecoveryStatus = "setup_recovery_completed"
)

type setupRecoveryDTO struct {
	Version int                     `json:"version"`
	Status  setupRecoveryStatus     `json:"status"`
	Stages  *setupRecoveryStagesDTO `json:"stages,omitempty"`
}

type setupRecoveryStagesDTO struct {
	Link  setupapply.ReleaseTransitionStatus `json:"link"`
	State setupapply.ReleaseTransitionStatus `json:"state"`
}

type setupRecoveryDependencies struct {
	newSignalScope func() (context.Context, context.CancelFunc)
	recover        func(context.Context) (setupapply.ReleaseTransitionResult, error)
}

func runSetupRecover(args []string, stdout io.Writer, stderr io.Writer) error {
	return runSetupRecoverWithDependencies(args, stdout, stderr, setupRecoveryDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) {
			return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		},
		recover: func(ctx context.Context) (setupapply.ReleaseTransitionResult, error) {
			return setupapply.RecoverUpdate(ctx, newSetupDatabaseInitializeRunner())
		},
	})
}

func runSetupRecoverWithDependencies(args []string, stdout io.Writer, stderr io.Writer, dependencies setupRecoveryDependencies) error {
	if stdout == nil || stderr == nil || dependencies.newSignalScope == nil || dependencies.recover == nil {
		return setupapply.ErrUnavailable
	}
	flags := flag.NewFlagSet("galleryd setup recover", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	jsonOutput := setupApplyBoolFlag{}
	timeout := setupApplyDurationFlag{value: defaultSetupRecoveryTimeout}
	flags.Var(&jsonOutput, "json", "write the closed result as JSON")
	flags.Var(&timeout, "timeout", "bounded overall recovery timeout")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || timeout.value <= 0 || timeout.value > maximumSetupRecoveryTimeout {
		return writeSetupRecoveryFailure(stdout, jsonOutput.value, setupRecoveryStatusInvalidInput, setupapply.ErrInvalidInput)
	}
	base, stop := dependencies.newSignalScope()
	if base == nil || stop == nil {
		return writeSetupRecoveryFailure(stdout, jsonOutput.value, setupRecoveryStatusUnavailable, setupapply.ErrUnavailable)
	}
	defer stop()
	ctx, cancel := context.WithTimeout(base, timeout.value)
	defer cancel()
	result, err := dependencies.recover(ctx)
	if err != nil {
		return writeSetupRecoveryFailure(stdout, jsonOutput.value, setupRecoveryStatusForError(err), setupUpdateErrorForError(err))
	}
	return writeSetupRecoveryResult(stdout, jsonOutput.value, result)
}

func writeSetupRecoveryResult(stdout io.Writer, jsonOutput bool, result setupapply.ReleaseTransitionResult) error {
	if !knownSetupRecoveryTransition(result.Link) || !knownSetupRecoveryTransition(result.State) {
		return writeSetupRecoveryFailure(stdout, jsonOutput, setupRecoveryStatusUnavailable, setupapply.ErrUnavailable)
	}
	stages := &setupRecoveryStagesDTO{Link: result.Link, State: result.State}
	return writeSetupRecoveryDTO(stdout, jsonOutput, setupRecoveryStatusCompleted, stages)
}

func writeSetupRecoveryFailure(stdout io.Writer, jsonOutput bool, status setupRecoveryStatus, result error) error {
	if err := writeSetupRecoveryDTO(stdout, jsonOutput, status, nil); err != nil {
		return err
	}
	return result
}

func writeSetupRecoveryDTO(stdout io.Writer, jsonOutput bool, status setupRecoveryStatus, stages *setupRecoveryStagesDTO) error {
	if jsonOutput {
		if err := json.NewEncoder(stdout).Encode(setupRecoveryDTO{Version: setupRecoveryVersion, Status: status, Stages: stages}); err != nil {
			return errors.New("write setup recovery result")
		}
		return nil
	}
	if _, err := fmt.Fprintf(stdout, "setup recover: %s\n", status); err != nil {
		return errors.New("write setup recovery result")
	}
	if stages != nil {
		if _, err := fmt.Fprintf(stdout, "link: %s\nstate: %s\n", stages.Link, stages.State); err != nil {
			return errors.New("write setup recovery result")
		}
	}
	return nil
}

func knownSetupRecoveryTransition(status setupapply.ReleaseTransitionStatus) bool {
	return status == setupapply.ReleaseTransitionStatusUpdated || status == setupapply.ReleaseTransitionStatusUnchanged
}

func setupRecoveryStatusForError(err error) setupRecoveryStatus {
	switch {
	case errors.Is(err, setupapply.ErrInvalidInput):
		return setupRecoveryStatusInvalidInput
	case errors.Is(err, setupapply.ErrConflict):
		return setupRecoveryStatusConflict
	case errors.Is(err, setupapply.ErrUnsafe):
		return setupRecoveryStatusUnsafe
	case errors.Is(err, setupapply.ErrUnsupported):
		return setupRecoveryStatusUnsupported
	default:
		return setupRecoveryStatusUnavailable
	}
}
