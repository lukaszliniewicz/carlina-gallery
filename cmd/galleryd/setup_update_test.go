package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

func TestSetupUpdateTimeoutLeavesMediaBuildMargin(t *testing.T) {
	if defaultSetupUpdateTimeout < minimumSetupApplyMediaBuildBudget+15*time.Minute || maximumSetupUpdateTimeout < defaultSetupUpdateTimeout {
		t.Fatalf("update timeout budget = default %s max %s media %s", defaultSetupUpdateTimeout, maximumSetupUpdateTimeout, minimumSetupApplyMediaBuildBudget)
	}
}

func TestRunSetupUpdateRejectsInitialOnlyAndInvalidArgumentsBeforeApply(t *testing.T) {
	for _, args := range [][]string{
		nil,
		{"--release-dir", "relative"},
		{"--release-dir", "/"},
		{"--release-dir", "/private/release", "--public-origin", "https://private.example"},
		{"--release-dir", "/private/release", "--active-key-id", "private-key"},
		{"--release-dir", "/private/release", "--profile", "wsl2"},
		{"--release-dir", "/private/release", "--release-dir", "/other"},
		{"--release-dir", "/private/release", "--timeout", "0s"},
		{"--release-dir", "/private/release", "--timeout", "91m"},
		{"--release-dir", "/private/release", "trailing-private-value"},
	} {
		t.Run(strings.Join(args, "_"), func(t *testing.T) {
			called := false
			var stdout, stderr bytes.Buffer
			err := runSetupUpdateWithDependencies(args, &stdout, &stderr, setupUpdateDependencies{
				newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
				apply: func(context.Context, string) (setupapply.UpdateResult, error) {
					called = true
					return setupapply.UpdateResult{}, nil
				},
			})
			if !errors.Is(err, setupapply.ErrInvalidInput) || called || stderr.Len() != 0 || stdout.String() != "setup update: setup_update_invalid_input\n" {
				t.Fatalf("error/called/stdout/stderr = %v/%t/%q/%q", err, called, stdout.String(), stderr.String())
			}
			for _, private := range []string{"private.example", "private-key", "trailing-private-value"} {
				if strings.Contains(stdout.String(), private) || strings.Contains(stderr.String(), private) {
					t.Fatalf("parser output leaked %q", private)
				}
			}
		})
	}
}

func TestRunSetupUpdateWritesClosedTextAndJSONResults(t *testing.T) {
	result := setupapply.UpdateResult{Release: setupapply.UpdateStageCompleted, Media: setupapply.UpdateStageUnchanged, Activation: setupapply.UpdateStageCompleted}
	dependencies := setupUpdateDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		apply: func(_ context.Context, source string) (setupapply.UpdateResult, error) {
			if source != "/private/release" {
				t.Fatalf("source = %q", source)
			}
			return result, nil
		},
	}
	var text bytes.Buffer
	if err := runSetupUpdateWithDependencies([]string{"--release-dir", "/private/release"}, &text, &bytes.Buffer{}, dependencies); err != nil {
		t.Fatal(err)
	}
	if text.String() != "setup update: setup_update_completed\nrelease: completed\nmedia: unchanged\nactivation: completed\n" {
		t.Fatalf("text = %q", text.String())
	}

	var output bytes.Buffer
	if err := runSetupUpdateWithDependencies([]string{"--json", "--release-dir", "/private/release"}, &output, &bytes.Buffer{}, dependencies); err != nil {
		t.Fatal(err)
	}
	var dto setupUpdateDTO
	if err := json.Unmarshal(output.Bytes(), &dto); err != nil {
		t.Fatal(err)
	}
	if dto.Version != setupUpdateVersion || dto.Status != setupUpdateStatusCompleted || dto.Stages == nil || dto.Stages.Release != setupapply.UpdateStageCompleted || dto.Stages.Media != setupapply.UpdateStageUnchanged {
		t.Fatalf("DTO = %#v", dto)
	}
}

func TestRunSetupUpdateMapsErrorsWithoutPartialOrPrivateOutput(t *testing.T) {
	for _, test := range []struct {
		name   string
		err    error
		status setupUpdateStatus
		want   error
	}{
		{name: "conflict", err: setupapply.ErrConflict, status: setupUpdateStatusConflict, want: setupapply.ErrConflict},
		{name: "unsafe", err: setupapply.ErrUnsafe, status: setupUpdateStatusUnsafe, want: setupapply.ErrUnsafe},
		{name: "unsupported", err: setupapply.ErrUnsupported, status: setupUpdateStatusUnsupported, want: setupapply.ErrUnsupported},
		{name: "internal", err: errors.New("private /path and token"), status: setupUpdateStatusUnavailable, want: setupapply.ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			err := runSetupUpdateWithDependencies([]string{"--json", "--release-dir", "/private/release"}, &stdout, &stderr, setupUpdateDependencies{
				newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
				apply: func(context.Context, string) (setupapply.UpdateResult, error) {
					return setupapply.UpdateResult{Release: setupapply.UpdateStageCompleted}, test.err
				},
			})
			if !errors.Is(err, test.want) || stderr.Len() != 0 {
				t.Fatalf("error/stderr = %v/%q", err, stderr.String())
			}
			var dto setupUpdateDTO
			if json.Unmarshal(stdout.Bytes(), &dto) != nil || dto.Status != test.status || dto.Stages != nil {
				t.Fatalf("DTO = %s", stdout.String())
			}
			if strings.Contains(stdout.String(), "private") || strings.Contains(stdout.String(), "/path") || strings.Contains(stdout.String(), "token") {
				t.Fatalf("failure output leaked: %s", stdout.String())
			}
		})
	}
}

func TestRunSetupUpdateProjectsOnlyClosedDatabaseDiagnostic(t *testing.T) {
	diagnostic := setupDatabaseInitializeDiagnostic{
		Checkpoint:       setupDatabaseInitializeCheckpointMigrationApply,
		MigrationVersion: 58,
		HasMigration:     true,
	}
	var output bytes.Buffer
	err := runSetupUpdateWithDependencies([]string{"--json", "--release-dir", "/private/release"}, &output, &bytes.Buffer{}, setupUpdateDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		apply: func(context.Context, string) (setupapply.UpdateResult, error) {
			return setupapply.UpdateResult{}, &setupUpdateDiagnosticError{err: setupapply.ErrUnavailable, diagnostic: diagnostic}
		},
	})
	if !errors.Is(err, setupapply.ErrUnavailable) {
		t.Fatalf("error = %v", err)
	}
	var dto setupUpdateDTO
	if json.Unmarshal(output.Bytes(), &dto) != nil || dto.Version != setupUpdateVersion || dto.Status != setupUpdateStatusUnavailable ||
		dto.Checkpoint != setupDatabaseInitializeCheckpointMigrationApply || dto.MigrationVersion != 58 || dto.Stages != nil {
		t.Fatalf("DTO = %s", output.String())
	}
	for _, private := range []string{"private", "/path", "token"} {
		if strings.Contains(output.String(), private) {
			t.Fatalf("output leaked %q: %s", private, output.String())
		}
	}
}

func TestRunSetupUpdateDoesNotProjectInvalidDiagnostic(t *testing.T) {
	var output bytes.Buffer
	err := runSetupUpdateWithDependencies([]string{"--json", "--release-dir", "/private/release"}, &output, &bytes.Buffer{}, setupUpdateDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		apply: func(context.Context, string) (setupapply.UpdateResult, error) {
			return setupapply.UpdateResult{}, &setupUpdateDiagnosticError{err: setupapply.ErrUnavailable, diagnostic: setupDatabaseInitializeDiagnostic{Checkpoint: "private"}}
		},
	})
	if !errors.Is(err, setupapply.ErrUnavailable) || strings.Contains(output.String(), "checkpoint") || strings.Contains(output.String(), "private") {
		t.Fatalf("error/output = %v/%q", err, output.String())
	}
}

func TestRunSetupUpdateRejectsUnknownStageProjection(t *testing.T) {
	var stdout bytes.Buffer
	err := runSetupUpdateWithDependencies([]string{"--release-dir", "/private/release"}, &stdout, &bytes.Buffer{}, setupUpdateDependencies{
		newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
		apply: func(context.Context, string) (setupapply.UpdateResult, error) {
			return setupapply.UpdateResult{Release: "private-stage", Media: setupapply.UpdateStageUnchanged, Activation: setupapply.UpdateStageCompleted}, nil
		},
	})
	if !errors.Is(err, setupapply.ErrUnavailable) || strings.Contains(stdout.String(), "private-stage") {
		t.Fatalf("error/output = %v/%q", err, stdout.String())
	}
}
