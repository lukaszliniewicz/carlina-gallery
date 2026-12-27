//go:build linux

package setupapply

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setupcheck"
)

type initialHostInspectionFunc func(context.Context, setup.InstallationDocument) setupcheck.InitialHostPreflightStatus

func (function initialHostInspectionFunc) InspectInitialHost(ctx context.Context, document setup.InstallationDocument) setupcheck.InitialHostPreflightStatus {
	return function(ctx, document)
}

func TestLinuxInitialHostPreflightMapsClosedSetupcheckOutcomes(t *testing.T) {
	for _, test := range []struct {
		status setupcheck.InitialHostPreflightStatus
		want   error
	}{
		{setupcheck.InitialHostPreflightPass, nil},
		{setupcheck.InitialHostPreflightUnsupported, ErrUnsupported},
		{setupcheck.InitialHostPreflightUnsafe, ErrUnsafe},
		{setupcheck.InitialHostPreflightConflict, ErrConflict},
		{setupcheck.InitialHostPreflightUnavailable, ErrUnavailable},
		{setupcheck.InitialHostPreflightStatus("unrecognized"), ErrUnavailable},
	} {
		t.Run(string(test.status), func(t *testing.T) {
			observed := setup.InstallationDocument{}
			preflight := linuxInitialHostPreflight{inspector: initialHostInspectionFunc(func(_ context.Context, document setup.InstallationDocument) setupcheck.InitialHostPreflightStatus {
				observed = document
				return test.status
			})}
			plan := initialApplyTestPlan(t)
			err := preflight.PreflightInitialHost(context.Background(), plan)
			if !errors.Is(err, test.want) {
				t.Fatalf("status %q mapped to %v, want %v", test.status, err, test.want)
			}
			if !reflect.DeepEqual(observed, plan.Authority.Installation) {
				t.Fatal("adapter did not pass the sealed installation document unchanged")
			}
		})
	}
}

func TestLinuxInitialHostPreflightNilInspectorFailsClosed(t *testing.T) {
	err := (linuxInitialHostPreflight{}).PreflightInitialHost(context.Background(), initialApplyTestPlan(t))
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("nil inspector error = %v, want ErrUnavailable", err)
	}
}
