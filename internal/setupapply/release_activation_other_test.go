//go:build !linux

package setupapply

import (
	"context"
	"errors"
	"testing"
)

func TestActivateInitialCandidateFailsClosedOffLinux(t *testing.T) {
	result, err := ActivateInitialCandidate(context.Background(), InitialPlan{}, "operation", nil)
	if result != (CandidateActivationResult{}) || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("ActivateInitialCandidate() = %#v, %v; want zero, unsupported", result, err)
	}
}
