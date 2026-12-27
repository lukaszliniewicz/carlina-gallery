package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setupapply"
)

func TestSetupBootstrapRotateRequiresExplicitConfirmationBeforeRotation(t *testing.T) {
	for _, args := range [][]string{nil, {"--json"}, {"--yes=false"}, {"--yes", "extra"}, {"--yes", "--timeout=0s"}, {"--yes", "--timeout=16m"}} {
		called := false
		var output bytes.Buffer
		err := runSetupBootstrapRotateWithDependencies(args, &output, &bytes.Buffer{}, setupBootstrapRotateDependencies{
			newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
			rotate: func(context.Context) (setupapply.BootstrapProofResult, error) {
				called = true
				return setupapply.BootstrapProofResult{}, nil
			},
		})
		if !errors.Is(err, setupapply.ErrInvalidInput) || called || strings.Contains(output.String(), "proof") {
			t.Fatalf("args=%q error=%v called=%v output=%q", args, err, called, output.String())
		}
	}
	if err := runSetup([]string{"bootstrap"}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "requires a target") {
		t.Fatalf("bootstrap dispatch error = %v", err)
	}
	if err := runSetup([]string{"bootstrap", "unknown"}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "unsupported setup bootstrap target") {
		t.Fatalf("bootstrap subtarget error = %v", err)
	}
}

func TestSetupBootstrapRotateWritesOnlyClosedResultsAndBoundsContext(t *testing.T) {
	for _, test := range []struct {
		name       string
		result     setupapply.BootstrapProofResult
		err        error
		wantStatus setupBootstrapRotateStatus
		wantErr    error
	}{
		{name: "created", result: setupapply.BootstrapProofResult{Status: setupapply.BootstrapProofStatusCreated}, wantStatus: setupBootstrapRotateStatusCompleted},
		{name: "closed", result: setupapply.BootstrapProofResult{Status: setupapply.BootstrapProofStatusClosed}, wantStatus: setupBootstrapRotateStatusClosed},
		{name: "pending", err: setupapply.ErrBootstrapPending, wantStatus: setupBootstrapRotateStatusPendingRecovery, wantErr: setupapply.ErrBootstrapPending},
		{name: "conflict", err: setupapply.ErrConflict, wantStatus: setupBootstrapRotateStatusConflict, wantErr: setupapply.ErrConflict},
		{name: "private unavailable", err: errors.New("proof=secret path=/private"), wantStatus: setupBootstrapRotateStatusUnavailable, wantErr: setupapply.ErrUnavailable},
	} {
		t.Run(test.name, func(t *testing.T) {
			var output bytes.Buffer
			called := false
			err := runSetupBootstrapRotateWithDependencies([]string{"--yes", "--json", "--timeout=3s"}, &output, &bytes.Buffer{}, setupBootstrapRotateDependencies{
				newSignalScope: func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) },
				rotate: func(ctx context.Context) (setupapply.BootstrapProofResult, error) {
					called = true
					deadline, ok := ctx.Deadline()
					if !ok || time.Until(deadline) <= 0 || time.Until(deadline) > 4*time.Second {
						t.Fatal("rotation context is not bounded")
					}
					return test.result, test.err
				},
			})
			if !called || !errors.Is(err, test.wantErr) {
				t.Fatalf("error=%v called=%v", err, called)
			}
			want := `{"version":1,"status":"` + string(test.wantStatus) + `"}` + "\n"
			if output.String() != want || strings.Contains(output.String(), "secret") || strings.Contains(output.String(), "/private") || strings.Contains(output.String(), "proof=") {
				t.Fatalf("closed output = %q want %q", output.String(), want)
			}
		})
	}
}
