//go:build !linux

package setupapply

import (
	"context"
	"errors"
	"testing"
)

func TestConvergeIdentityAndDataFailsClosedOffLinux(t *testing.T) {
	result, err := ConvergeIdentityAndData(context.Background(), InitialPlan{})
	if result != (HostResult{}) || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("ConvergeIdentityAndData() = %#v, %v", result, err)
	}
}
