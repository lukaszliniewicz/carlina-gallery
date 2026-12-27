package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

func TestSetupUninstallRequiresExplicitConfirmationBeforeCallback(t *testing.T) {
	called := 0
	dependencies := setupUninstallDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		uninstall: func(context.Context) (setupapply.UninstallResult, error) {
			called++
			return setupapply.UninstallResult{}, nil
		},
	}
	for _, args := range [][]string{nil, {"--yes=false"}, {"--yes", "trailing"}, {"--yes", "--timeout", "0s"}, {"--yes", "--timeout", "61m"}, {"--yes", "--yes"}} {
		var stdout bytes.Buffer
		err := runSetupUninstallWithDependencies(args, &stdout, &bytes.Buffer{}, dependencies)
		if !errors.Is(err, setupapply.ErrInvalidInput) || called != 0 || !strings.Contains(stdout.String(), "setup_uninstall_invalid_input") {
			t.Fatalf("args=%q error/calls/output = %v/%d/%q", args, err, called, stdout.String())
		}
	}
}

func TestSetupDispatchIncludesUninstall(t *testing.T) {
	var output bytes.Buffer
	err := runSetup([]string{"uninstall"}, &output, &bytes.Buffer{})
	if !errors.Is(err, setupapply.ErrInvalidInput) || !strings.Contains(output.String(), "setup_uninstall_invalid_input") {
		t.Fatalf("setup uninstall dispatch = %v / %q", err, output.String())
	}
}

func TestSetupUninstallWritesClosedResults(t *testing.T) {
	result := setupapply.UninstallResult{Status: setupapply.UninstallStatusCompleted}
	dependencies := setupUninstallDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		uninstall:      func(context.Context) (setupapply.UninstallResult, error) { return result, nil },
	}
	var output bytes.Buffer
	if err := runSetupUninstallWithDependencies([]string{"--yes", "--json"}, &output, &bytes.Buffer{}, dependencies); err != nil {
		t.Fatal(err)
	}
	var dto setupUninstallDTO
	if err := json.Unmarshal(output.Bytes(), &dto); err != nil || dto.Status != setupUninstallStatusCompleted || dto.Artifacts != setupapply.UninstallStatusCompleted || !reflect.DeepEqual(dto.Retained, setupUninstallRetainedClasses) {
		t.Fatalf("uninstall JSON = %#v / %v", dto, err)
	}
	result.Status = setupapply.UninstallStatusUnchanged
	output.Reset()
	if err := runSetupUninstallWithDependencies([]string{"--yes"}, &output, &bytes.Buffer{}, dependencies); err != nil ||
		!strings.Contains(output.String(), "artifacts: unchanged") || !strings.Contains(output.String(), "database and role") {
		t.Fatalf("uninstall text = %v / %q", err, output.String())
	}
}

func TestSetupUninstallRedactsFailuresAndRejectsUnknownResult(t *testing.T) {
	dependencies := setupUninstallDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		uninstall: func(context.Context) (setupapply.UninstallResult, error) {
			return setupapply.UninstallResult{}, errors.New("private unit and path")
		},
	}
	var output bytes.Buffer
	err := runSetupUninstallWithDependencies([]string{"--yes", "--json"}, &output, &bytes.Buffer{}, dependencies)
	if !errors.Is(err, setupapply.ErrUnavailable) || strings.Contains(output.String(), "private") || !strings.Contains(output.String(), "setup_uninstall_unavailable") {
		t.Fatalf("uninstall failure = %v / %q", err, output.String())
	}
	dependencies.uninstall = func(context.Context) (setupapply.UninstallResult, error) {
		return setupapply.UninstallResult{Status: "private"}, nil
	}
	output.Reset()
	err = runSetupUninstallWithDependencies([]string{"--yes", "--json"}, &output, &bytes.Buffer{}, dependencies)
	if !errors.Is(err, setupapply.ErrUnavailable) || strings.Contains(output.String(), "private") {
		t.Fatalf("unknown result = %v / %q", err, output.String())
	}
}
