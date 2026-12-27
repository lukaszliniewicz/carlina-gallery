//go:build !linux

package setupapply

import (
	"context"
	"errors"
	"testing"
)

func TestConvergeKeyMaterialFailsClosedOffLinux(t *testing.T) {
	result, err := ConvergeKeyMaterial(context.Background(), InitialPlan{})
	if result != (KeyMaterialResult{}) || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("ConvergeKeyMaterial() = %#v, %v", result, err)
	}
}
