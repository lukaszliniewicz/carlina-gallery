//go:build !linux

package setupapply

import (
	"context"
	"errors"
	"testing"
)

func TestConvergeMediaStackFailsClosedOutsideLinux(t *testing.T) {
	for _, call := range []struct {
		name string
		call func() (MediaStackResult, error)
	}{
		{name: "prepared", call: func() (MediaStackResult, error) {
			return ConvergePreparedMediaStack(context.Background(), InitialPlan{}, "operation")
		}},
		{name: "current", call: func() (MediaStackResult, error) {
			return ConvergeCurrentMediaStack(context.Background(), InitialPlan{})
		}},
	} {
		t.Run(call.name, func(t *testing.T) {
			result, err := call.call()
			if result != (MediaStackResult{}) || !errors.Is(err, ErrUnsupported) {
				t.Fatalf("result/error = %#v, %v; want unsupported", result, err)
			}
		})
	}
}
