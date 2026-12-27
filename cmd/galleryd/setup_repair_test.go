package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

func TestSetupRepairRequiresExplicitConfirmationBeforeCallback(t *testing.T) {
	called := 0
	dependencies := setupRepairDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		repair: func(context.Context) (setupapply.RepairResult, error) {
			called++
			return setupapply.RepairResult{}, nil
		},
	}
	for _, args := range [][]string{nil, {"--yes=false"}, {"--yes", "trailing"}, {"--yes", "--timeout", "0s"}, {"--yes", "--yes"}} {
		var stdout bytes.Buffer
		err := runSetupRepairWithDependencies(args, &stdout, &bytes.Buffer{}, dependencies)
		if !errors.Is(err, setupapply.ErrInvalidInput) || called != 0 || !strings.Contains(stdout.String(), "setup_repair_invalid_input") {
			t.Fatalf("args=%q error/calls/output = %v/%d/%q", args, err, called, stdout.String())
		}
	}
}

func TestSetupRepairWritesClosedJSONAndRedactsFailure(t *testing.T) {
	dependencies := setupRepairDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		repair: func(context.Context) (setupapply.RepairResult, error) {
			return setupapply.RepairResult{Runtime: setupapply.RepairStageUnchanged, Link: setupapply.RepairStageCompleted,
				Lifecycle: setupapply.RepairStageCompleted, Readiness: setupapply.RepairStageCompleted}, nil
		},
	}
	var stdout bytes.Buffer
	if err := runSetupRepairWithDependencies([]string{"--yes", "--json"}, &stdout, &bytes.Buffer{}, dependencies); err != nil {
		t.Fatal(err)
	}
	var dto setupRepairDTO
	if err := json.Unmarshal(stdout.Bytes(), &dto); err != nil || dto.Status != setupRepairStatusCompleted || dto.Stages == nil || dto.Stages.Link != setupapply.RepairStageCompleted {
		t.Fatalf("repair JSON = %#v / %v", dto, err)
	}

	dependencies.repair = func(context.Context) (setupapply.RepairResult, error) {
		return setupapply.RepairResult{}, errors.New("private path and output")
	}
	stdout.Reset()
	err := runSetupRepairWithDependencies([]string{"--yes", "--json"}, &stdout, &bytes.Buffer{}, dependencies)
	if !errors.Is(err, setupapply.ErrUnavailable) || strings.Contains(stdout.String(), "private") || !strings.Contains(stdout.String(), "setup_repair_unavailable") {
		t.Fatalf("repair failure = %v / %q", err, stdout.String())
	}
}

func TestSetupRepairRejectsUnknownStageProjection(t *testing.T) {
	dependencies := setupRepairDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		repair: func(context.Context) (setupapply.RepairResult, error) {
			return setupapply.RepairResult{Runtime: "private", Link: setupapply.RepairStageCompleted,
				Lifecycle: setupapply.RepairStageCompleted, Readiness: setupapply.RepairStageCompleted}, nil
		},
	}
	var stdout bytes.Buffer
	err := runSetupRepairWithDependencies([]string{"--yes", "--json"}, &stdout, &bytes.Buffer{}, dependencies)
	if !errors.Is(err, setupapply.ErrUnavailable) || strings.Contains(stdout.String(), "private") {
		t.Fatalf("unknown stage = %v / %q", err, stdout.String())
	}
}
