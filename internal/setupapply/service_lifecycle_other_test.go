//go:build !linux

package setupapply

import (
	"context"
	"errors"
	"github.com/lukaszliniewicz/carlina-gallery/internal/setup"
	"testing"
)

func TestInitialBaselineServiceLifecycleFailsClosedOffLinux(t *testing.T) {
	controller := NewInitialBaselineServiceLifecycleController()
	for _, call := range []func(context.Context, setup.InstallationDocument) (InitialBaselineServiceLifecycleResult, error){
		controller.StopInitialBaseline,
		controller.DaemonReloadInitialBaseline,
		controller.EnableInitialBaseline,
		controller.StartInitialBaseline,
	} {
		result, err := call(context.Background(), initialApplyTestPlan(t).Authority.Installation)
		if result != (InitialBaselineServiceLifecycleResult{}) || !errors.Is(err, ErrUnsupported) {
			t.Fatalf("off-linux lifecycle result = %#v, %v", result, err)
		}
	}
}
