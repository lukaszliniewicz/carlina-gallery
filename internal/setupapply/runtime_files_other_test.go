//go:build !linux

package setupapply

import (
	"context"
	"errors"
	"testing"
)

func TestConvergeRuntimeFilesFailsClosedOffLinux(t *testing.T) {
	result, err := ConvergeRuntimeFiles(context.Background(), InitialPlan{})
	if result != (RuntimeFilesResult{}) || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("ConvergeRuntimeFiles() = %#v, %v", result, err)
	}
}
