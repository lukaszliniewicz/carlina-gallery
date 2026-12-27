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

func TestRunSetupRollbackAcceptsNoReleaseOrOperationInput(t *testing.T) {
	for _, args := range [][]string{{"--release-dir", "/private/release"}, {"--operation-id", "private-operation"}, {"private-revision"}, {"--timeout", "0s"}, {"--timeout", "31m"}} {
		called := false
		var stdout, stderr bytes.Buffer
		err := runSetupRollbackWithDependencies(args, &stdout, &stderr, setupRollbackDependencies{
			newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
			rollback: func(context.Context) (setupapply.UpdateResult, error) {
				called = true
				return setupapply.UpdateResult{}, nil
			},
		})
		if !errors.Is(err, setupapply.ErrInvalidInput) || called || stderr.Len() != 0 || stdout.String() != "setup rollback: setup_rollback_invalid_input\n" {
			t.Fatalf("args/error/called/output = %#v/%v/%t/%q", args, err, called, stdout.String())
		}
		if strings.Contains(stdout.String(), "private") || strings.Contains(stderr.String(), "private") {
			t.Fatalf("rollback parser leaked input: %q/%q", stdout.String(), stderr.String())
		}
	}
}

func TestRunSetupRollbackWritesClosedResult(t *testing.T) {
	dependencies := setupRollbackDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		rollback: func(context.Context) (setupapply.UpdateResult, error) {
			return setupapply.UpdateResult{Release: setupapply.UpdateStageUnchanged, Media: setupapply.UpdateStageUnchanged, Activation: setupapply.UpdateStageCompleted}, nil
		},
	}
	var text bytes.Buffer
	if err := runSetupRollbackWithDependencies(nil, &text, &bytes.Buffer{}, dependencies); err != nil {
		t.Fatal(err)
	}
	if text.String() != "setup rollback: setup_rollback_completed\nrelease: unchanged\nmedia: unchanged\nactivation: completed\n" {
		t.Fatalf("text = %q", text.String())
	}
	var output bytes.Buffer
	if err := runSetupRollbackWithDependencies([]string{"--json"}, &output, &bytes.Buffer{}, dependencies); err != nil {
		t.Fatal(err)
	}
	var dto setupRollbackDTO
	if err := json.Unmarshal(output.Bytes(), &dto); err != nil {
		t.Fatal(err)
	}
	if dto.Version != setupRollbackVersion || dto.Status != setupRollbackStatusCompleted || dto.Stages == nil || dto.Stages.Activation != setupapply.UpdateStageCompleted {
		t.Fatalf("DTO = %#v", dto)
	}
}

func TestRunSetupRollbackRedactsFailureAndPartialStages(t *testing.T) {
	var output bytes.Buffer
	err := runSetupRollbackWithDependencies([]string{"--json"}, &output, &bytes.Buffer{}, setupRollbackDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		rollback: func(context.Context) (setupapply.UpdateResult, error) {
			return setupapply.UpdateResult{Release: setupapply.UpdateStageCompleted}, errors.New("private rollback path")
		},
	})
	if !errors.Is(err, setupapply.ErrUnavailable) {
		t.Fatalf("error = %v", err)
	}
	var dto setupRollbackDTO
	if json.Unmarshal(output.Bytes(), &dto) != nil || dto.Status != setupRollbackStatusUnavailable || dto.Stages != nil || strings.Contains(output.String(), "private") {
		t.Fatalf("DTO = %s", output.String())
	}
}
