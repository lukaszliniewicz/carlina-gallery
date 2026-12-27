//go:build !linux

package setupapply

import (
	"context"
	"errors"
	"testing"
)

func TestInitializeSwitchedReleaseDatabaseFailsClosedOffLinux(t *testing.T) {
	if result, err := InitializeSwitchedReleaseDatabase(context.Background(), InitialPlan{}, "operation", nil); result != (ReleaseDatabaseResult{}) || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("InitializeSwitchedReleaseDatabase() = %#v, %v", result, err)
	}
}
