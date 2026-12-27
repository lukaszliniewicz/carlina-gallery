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

func TestRunSetupRecoverRejectsArgumentsBeforeRecovery(t *testing.T) {
	for _, args := range [][]string{{"--timeout", "0s"}, {"--timeout", "31m"}, {"private-operation"}, {"--release-dir", "/private/release"}} {
		called := false
		var stdout, stderr bytes.Buffer
		err := runSetupRecoverWithDependencies(args, &stdout, &stderr, setupRecoveryDependencies{
			newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
			recover: func(context.Context) (setupapply.ReleaseTransitionResult, error) {
				called = true
				return setupapply.ReleaseTransitionResult{}, nil
			},
		})
		if !errors.Is(err, setupapply.ErrInvalidInput) || called || stderr.Len() != 0 || stdout.String() != "setup recover: setup_recovery_invalid_input\n" {
			t.Fatalf("args/error/called/output = %#v/%v/%t/%q", args, err, called, stdout.String())
		}
		if strings.Contains(stdout.String(), "private") || strings.Contains(stderr.String(), "private") {
			t.Fatalf("recovery parser leaked input: %q/%q", stdout.String(), stderr.String())
		}
	}
}

func TestRunSetupRecoverWritesClosedResult(t *testing.T) {
	dependencies := setupRecoveryDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		recover: func(context.Context) (setupapply.ReleaseTransitionResult, error) {
			return setupapply.ReleaseTransitionResult{Link: setupapply.ReleaseTransitionStatusUpdated, State: setupapply.ReleaseTransitionStatusUnchanged}, nil
		},
	}
	var text bytes.Buffer
	if err := runSetupRecoverWithDependencies(nil, &text, &bytes.Buffer{}, dependencies); err != nil {
		t.Fatal(err)
	}
	if text.String() != "setup recover: setup_recovery_completed\nlink: updated\nstate: unchanged\n" {
		t.Fatalf("text = %q", text.String())
	}
	var output bytes.Buffer
	if err := runSetupRecoverWithDependencies([]string{"--json"}, &output, &bytes.Buffer{}, dependencies); err != nil {
		t.Fatal(err)
	}
	var dto setupRecoveryDTO
	if err := json.Unmarshal(output.Bytes(), &dto); err != nil {
		t.Fatal(err)
	}
	if dto.Version != setupRecoveryVersion || dto.Status != setupRecoveryStatusCompleted || dto.Stages == nil || dto.Stages.Link != setupapply.ReleaseTransitionStatusUpdated {
		t.Fatalf("DTO = %#v", dto)
	}
}

func TestRunSetupRecoverRedactsFailureAndUnknownProjection(t *testing.T) {
	for _, test := range []struct {
		name   string
		result setupapply.ReleaseTransitionResult
		err    error
		status setupRecoveryStatus
	}{
		{name: "conflict", err: setupapply.ErrConflict, status: setupRecoveryStatusConflict},
		{name: "internal", err: errors.New("private operation and path"), status: setupRecoveryStatusUnavailable},
		{name: "unknown result", result: setupapply.ReleaseTransitionResult{Link: "private-stage", State: setupapply.ReleaseTransitionStatusUpdated}, status: setupRecoveryStatusUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			err := runSetupRecoverWithDependencies([]string{"--json"}, &output, &bytes.Buffer{}, setupRecoveryDependencies{
				newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
				recover:        func(context.Context) (setupapply.ReleaseTransitionResult, error) { return test.result, test.err },
			})
			if err == nil {
				t.Fatal("error = nil")
			}
			var dto setupRecoveryDTO
			if json.Unmarshal(output.Bytes(), &dto) != nil || dto.Status != test.status || dto.Stages != nil {
				t.Fatalf("DTO = %s", output.String())
			}
			if strings.Contains(output.String(), "private") || strings.Contains(output.String(), "path") {
				t.Fatalf("output leaked: %s", output.String())
			}
		})
	}
}
