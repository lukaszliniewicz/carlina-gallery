//go:build !linux

package setupapply

import (
	"context"
	"errors"
	"testing"
)

func TestApplyInitialFailsClosedOffLinux(t *testing.T) {
	result, err := ApplyInitial(context.Background(), initialApplyTestPlan(t), "/private/release", nil, nil)
	if !errors.Is(err, ErrUnsupported) {
		t.Fatalf("non-Linux apply error = %v, want ErrUnsupported", err)
	}
	assertClosedInitialApplyResult(t, result)
}
