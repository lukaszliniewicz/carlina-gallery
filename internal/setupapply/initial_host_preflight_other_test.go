//go:build !linux

package setupapply

import (
	"context"
	"errors"
	"testing"
)

func TestInitialHostPreflightFailsClosedOffLinux(t *testing.T) {
	err := NewInitialHostPreflight().PreflightInitialHost(context.Background(), initialApplyTestPlan(t))
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("non-Linux preflight error = %v, want ErrUnsupported", err)
	}
}
