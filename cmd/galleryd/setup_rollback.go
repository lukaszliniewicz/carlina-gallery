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
	setupRollbackVersion        = 1
	defaultSetupRollbackTimeout = 15 * time.Minute
	maximumSetupRollbackTimeout = 30 * time.Minute
)

type setupRollbackStatus string

const (
	setupRollbackStatusInvalidInput setupRollbackStatus = "setup_rollback_invalid_input"
	setupRollbackStatusConflict     setupRollbackStatus = "setup_rollback_conflict"
	setupRollbackStatusUnsafe       setupRollbackStatus = "setup_rollback_unsafe"
	setupRollbackStatusUnsupported  setupRollbackStatus = "setup_rollback_unsupported"
	setupRollbackStatusUnavailable  setupRollbackStatus = "setup_rollback_unavailable"
	setupRollbackStatusCompleted    setupRollbackStatus = "setup_rollback_completed"
)

type setupRollbackDTO struct {
	Version int                   `json:"version"`
	Status  setupRollbackStatus   `json:"status"`
	Stages  *setupUpdateStagesDTO `json:"stages,omitempty"`
}

type setupRollbackDependencies struct {
	newSignalScope func() (context.Context, context.CancelFunc)
	rollback       func(context.Context) (setupapply.UpdateResult, error)
}

func runSetupRollback(args []string, stdout io.Writer, stderr io.Writer) error {
	return runSetupRollbackWithDependencies(args, stdout, stderr, setupRollbackDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) {
			return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		},
		rollback: func(ctx context.Context) (setupapply.UpdateResult, error) {
			return setupapply.ApplyRollback(ctx, newSetupDatabaseInitializeRunner())
		},
	})
}

func runSetupRollbackWithDependencies(args []string, stdout io.Writer, stderr io.Writer, dependencies setupRollbackDependencies) error {
	if stdout == nil || stderr == nil || dependencies.newSignalScope == nil || dependencies.rollback == nil {
		return setupapply.ErrUnavailable
	}
	flags := flag.NewFlagSet("galleryd setup rollback", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	jsonOutput := setupApplyBoolFlag{}
	timeout := setupApplyDurationFlag{value: defaultSetupRollbackTimeout}
	flags.Var(&jsonOutput, "json", "write the closed result as JSON")
	flags.Var(&timeout, "timeout", "bounded overall rollback timeout")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || timeout.value <= 0 || timeout.value > maximumSetupRollbackTimeout {
		return writeSetupRollbackFailure(stdout, jsonOutput.value, setupRollbackStatusInvalidInput, setupapply.ErrInvalidInput)
	}
	base, stop := dependencies.newSignalScope()
	if base == nil || stop == nil {
		return writeSetupRollbackFailure(stdout, jsonOutput.value, setupRollbackStatusUnavailable, setupapply.ErrUnavailable)
	}
	defer stop()
	ctx, cancel := context.WithTimeout(base, timeout.value)
	defer cancel()
	result, err := dependencies.rollback(ctx)
	if err != nil {
		return writeSetupRollbackFailure(stdout, jsonOutput.value, setupRollbackStatusForError(err), setupUpdateErrorForError(err))
	}
	stages, ok := setupUpdateStages(result)
	if !ok {
		return writeSetupRollbackFailure(stdout, jsonOutput.value, setupRollbackStatusUnavailable, setupapply.ErrUnavailable)
	}
	return writeSetupRollbackDTO(stdout, jsonOutput.value, setupRollbackStatusCompleted, &stages)
}

func writeSetupRollbackFailure(stdout io.Writer, jsonOutput bool, status setupRollbackStatus, result error) error {
	if err := writeSetupRollbackDTO(stdout, jsonOutput, status, nil); err != nil {
		return err
	}
	return result
}

func writeSetupRollbackDTO(stdout io.Writer, jsonOutput bool, status setupRollbackStatus, stages *setupUpdateStagesDTO) error {
	if jsonOutput {
		if err := json.NewEncoder(stdout).Encode(setupRollbackDTO{Version: setupRollbackVersion, Status: status, Stages: stages}); err != nil {
			return errors.New("write setup rollback result")
		}
		return nil
	}
	if _, err := fmt.Fprintf(stdout, "setup rollback: %s\n", status); err != nil {
		return errors.New("write setup rollback result")
	}
	if stages != nil {
		if _, err := fmt.Fprintf(stdout, "release: %s\nmedia: %s\nactivation: %s\n", stages.Release, stages.Media, stages.Activation); err != nil {
			return errors.New("write setup rollback result")
		}
	}
	return nil
}

func setupRollbackStatusForError(err error) setupRollbackStatus {
	switch {
	case errors.Is(err, setupapply.ErrInvalidInput):
		return setupRollbackStatusInvalidInput
	case errors.Is(err, setupapply.ErrConflict):
		return setupRollbackStatusConflict
	case errors.Is(err, setupapply.ErrUnsafe):
		return setupRollbackStatusUnsafe
	case errors.Is(err, setupapply.ErrUnsupported):
		return setupRollbackStatusUnsupported
	default:
		return setupRollbackStatusUnavailable
	}
}
