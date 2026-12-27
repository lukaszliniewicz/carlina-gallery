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
	setupRepairVersion        = 1
	defaultSetupRepairTimeout = 5 * time.Minute
	maximumSetupRepairTimeout = 15 * time.Minute
)

type setupRepairStatus string

const (
	setupRepairStatusInvalidInput setupRepairStatus = "setup_repair_invalid_input"
	setupRepairStatusConflict     setupRepairStatus = "setup_repair_conflict"
	setupRepairStatusUnsafe       setupRepairStatus = "setup_repair_unsafe"
	setupRepairStatusUnsupported  setupRepairStatus = "setup_repair_unsupported"
	setupRepairStatusUnavailable  setupRepairStatus = "setup_repair_unavailable"
	setupRepairStatusCompleted    setupRepairStatus = "setup_repair_completed"
)

type setupRepairDTO struct {
	Version int                   `json:"version"`
	Status  setupRepairStatus     `json:"status"`
	Stages  *setupRepairStagesDTO `json:"stages,omitempty"`
}

type setupRepairStagesDTO struct {
	Runtime   setupapply.RepairStageStatus `json:"runtime"`
	Link      setupapply.RepairStageStatus `json:"link"`
	Lifecycle setupapply.RepairStageStatus `json:"lifecycle"`
	Readiness setupapply.RepairStageStatus `json:"readiness"`
}

type setupRepairDependencies struct {
	newSignalScope func() (context.Context, context.CancelFunc)
	repair         func(context.Context) (setupapply.RepairResult, error)
}

func runSetupRepair(args []string, stdout io.Writer, stderr io.Writer) error {
	return runSetupRepairWithDependencies(args, stdout, stderr, setupRepairDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) {
			return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		},
		repair: setupapply.RepairInstalled,
	})
}

func runSetupRepairWithDependencies(args []string, stdout io.Writer, stderr io.Writer, dependencies setupRepairDependencies) error {
	if stdout == nil || stderr == nil || dependencies.newSignalScope == nil || dependencies.repair == nil {
		return setupapply.ErrUnavailable
	}
	flags := flag.NewFlagSet("galleryd setup repair", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	jsonOutput := setupApplyBoolFlag{}
	confirmed := setupApplyBoolFlag{}
	timeout := setupApplyDurationFlag{value: defaultSetupRepairTimeout}
	flags.Var(&jsonOutput, "json", "write the closed result as JSON")
	flags.Var(&confirmed, "yes", "confirm bounded derived-state repair")
	flags.Var(&timeout, "timeout", "bounded overall repair timeout")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || !confirmed.set || !confirmed.value || timeout.value <= 0 || timeout.value > maximumSetupRepairTimeout {
		return writeSetupRepairFailure(stdout, jsonOutput.value, setupRepairStatusInvalidInput, setupapply.ErrInvalidInput)
	}
	base, stop := dependencies.newSignalScope()
	if base == nil || stop == nil {
		return writeSetupRepairFailure(stdout, jsonOutput.value, setupRepairStatusUnavailable, setupapply.ErrUnavailable)
	}
	defer stop()
	ctx, cancel := context.WithTimeout(base, timeout.value)
	defer cancel()
	result, err := dependencies.repair(ctx)
	if err != nil {
		return writeSetupRepairFailure(stdout, jsonOutput.value, setupRepairStatusForError(err), setupRepairErrorForError(err))
	}
	stages, ok := setupRepairStages(result)
	if !ok {
		return writeSetupRepairFailure(stdout, jsonOutput.value, setupRepairStatusUnavailable, setupapply.ErrUnavailable)
	}
	return writeSetupRepairDTO(stdout, jsonOutput.value, setupRepairStatusCompleted, &stages)
}

func setupRepairStages(result setupapply.RepairResult) (setupRepairStagesDTO, bool) {
	stages := setupRepairStagesDTO{Runtime: result.Runtime, Link: result.Link, Lifecycle: result.Lifecycle, Readiness: result.Readiness}
	for _, status := range []setupapply.RepairStageStatus{stages.Runtime, stages.Link, stages.Lifecycle, stages.Readiness} {
		switch status {
		case setupapply.RepairStageUnchanged, setupapply.RepairStageCompleted:
		default:
			return setupRepairStagesDTO{}, false
		}
	}
	return stages, true
}

func writeSetupRepairFailure(stdout io.Writer, jsonOutput bool, status setupRepairStatus, result error) error {
	if err := writeSetupRepairDTO(stdout, jsonOutput, status, nil); err != nil {
		return err
	}
	return result
}

func writeSetupRepairDTO(stdout io.Writer, jsonOutput bool, status setupRepairStatus, stages *setupRepairStagesDTO) error {
	if jsonOutput {
		if err := json.NewEncoder(stdout).Encode(setupRepairDTO{Version: setupRepairVersion, Status: status, Stages: stages}); err != nil {
			return errors.New("write setup repair result")
		}
		return nil
	}
	if _, err := fmt.Fprintf(stdout, "setup repair: %s\n", status); err != nil {
		return errors.New("write setup repair result")
	}
	if stages != nil {
		if _, err := fmt.Fprintf(stdout, "runtime: %s\nlink: %s\nlifecycle: %s\nreadiness: %s\n",
			stages.Runtime, stages.Link, stages.Lifecycle, stages.Readiness); err != nil {
			return errors.New("write setup repair result")
		}
	}
	return nil
}

func setupRepairStatusForError(err error) setupRepairStatus {
	switch {
	case errors.Is(err, setupapply.ErrInvalidInput):
		return setupRepairStatusInvalidInput
	case errors.Is(err, setupapply.ErrConflict):
		return setupRepairStatusConflict
	case errors.Is(err, setupapply.ErrUnsafe):
		return setupRepairStatusUnsafe
	case errors.Is(err, setupapply.ErrUnsupported):
		return setupRepairStatusUnsupported
	default:
		return setupRepairStatusUnavailable
	}
}

func setupRepairErrorForError(err error) error {
	switch {
	case errors.Is(err, setupapply.ErrInvalidInput), errors.Is(err, setupapply.ErrConflict), errors.Is(err, setupapply.ErrUnsafe), errors.Is(err, setupapply.ErrUnsupported):
		return err
	default:
		return setupapply.ErrUnavailable
	}
}
