//go:build !linux

package setupapply

import (
	"context"
	"errors"
	"testing"
)

func TestReleaseTransitionFailsClosedOffLinux(t *testing.T) {
	if result, err := SwitchPreparedRelease(context.Background(), InitialPlan{}, "operation"); result != (ReleaseTransitionResult{}) || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("SwitchPreparedRelease() = %#v, %v", result, err)
	}
	if result, err := RecoverSwitchedRelease(context.Background(), InitialPlan{}); result != (ReleaseTransitionResult{}) || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("RecoverSwitchedRelease() = %#v, %v", result, err)
	}
}
