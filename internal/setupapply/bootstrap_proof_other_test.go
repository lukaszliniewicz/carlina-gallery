//go:build !linux

package setupapply

import (
	"context"
	"errors"
	"testing"
)

func TestProvisionBootstrapProofFailsClosedOutsideLinux(t *testing.T) {
	if _, err := ProvisionBootstrapProof(context.Background(), InitialPlan{}, "operation", nil); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("ProvisionBootstrapProof() error = %v, want unsupported", err)
	}
}
